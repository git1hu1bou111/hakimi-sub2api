import copy
import json
import os
import tempfile
import unittest
import time
import http.client
from unittest import mock
from pathlib import Path
from rpc_failover import Proxy, UpstreamFailure, validate_request, validate_response, load_config, filter_log_contracts, http_transport, _blocking_http_transport, BoundedHTTPServer

HASH = '0x' + '1'*64
TOPIC = '0x' + '2'*64


def req(method='eth_blockNumber', params=None, ident=1):
    return {'jsonrpc': '2.0', 'id': ident, 'method': method, 'params': [] if params is None else params}


def ok(request, value):
    return {'jsonrpc': '2.0', 'id': request['id'], 'result': value}


class Clock:
    def __init__(self): self.value = 100.0; self.sleeps=[]
    def __call__(self): return self.value
    def sleep(self, value): self.sleeps.append(value); self.value += value


class Transport:
    def __init__(self): self.calls=[]; self.handlers={}; self.chain_ids={}
    def __call__(self,url,payload,timeout,max_bytes):
        self.calls.append((url, copy.deepcopy(payload),timeout))
        if isinstance(payload,dict) and payload['method']=='eth_chainId':
            value=self.chain_ids.get(url,'0x38')
            if isinstance(value,tuple): return value
            return 200,{},json.dumps(ok(payload,value)).encode()
        handler=self.handlers.get(url)
        if handler:
            value=handler(payload)
            if isinstance(value,Exception): raise value
            return value
        if isinstance(payload,list): response=[ok(p,'0x20') for p in reversed(payload)]
        else: response=ok(payload,'0x20')
        return 200,{},json.dumps(response).encode()


class ProxyTest(unittest.TestCase):
    def setUp(self):
        self.clock=Clock(); self.transport=Transport()
        self.config={'listen':'127.0.0.1','port':18081,'timeout_seconds':1.5,'request_budget_seconds':4.2,
                     'all_failed_backoff_seconds':1.5,'endpoint_cooldown_seconds':5,
                     'max_cooldown_seconds':300,
                     'chains':{'bsc':{'chain_id':56,'endpoints':[
                         {'name':'primary','url':'https://primary.example/private-key'},
                         {'name':'backup','url':'https://backup.example/'},
                     ]}}}
        self.proxy=Proxy(self.config,self.transport,self.clock,self.clock.sleep)
    def test_quota_fails_over_without_mutating_payload_and_sticks(self):
        self.transport.handlers['https://primary.example/private-key']=lambda p:(429,{'Retry-After':'20'},json.dumps({'error':{'code':429,'message':'Monthly capacity limit exceeded'}}).encode())
        payload=req(ident='request-17'); before=copy.deepcopy(payload)
        status,result=self.proxy.handle('bsc',payload)
        self.assertEqual(status,200); self.assertEqual(result,ok(payload,'0x20')); self.assertEqual(payload,before)
        primary=self.proxy.chains['bsc']['endpoints'][0]
        self.assertEqual(primary.last_error,'quota_exhausted'); self.assertGreaterEqual(primary.disabled_until,self.clock()+300)
        count=len(self.transport.calls)
        self.proxy.handle('bsc',req(ident=18))
        self.assertEqual(len(self.transport.calls)-count,1)
        self.assertEqual(self.transport.calls[-1][0],'https://backup.example/')
    def test_all_failed_backoff_stops_upstream_hotloop_and_recovers(self):
        for e in self.proxy.chains['bsc']['endpoints']:
            self.transport.handlers[e.url]=lambda p:(503,{},b'<html>down</html>')
        self.assertEqual(self.proxy.handle('bsc',req())[0],503)
        first=len(self.transport.calls)
        self.assertEqual(self.proxy.handle('bsc',req())[0],503)
        self.assertEqual(len(self.transport.calls),first)
        self.assertTrue(all(s<=3 for s in self.clock.sleeps))
        self.clock.value+=6
        self.transport.handlers.clear()
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
    def test_active_block_does_not_extend_forever(self):
        chain=self.proxy.chains['bsc']; chain['blocked_until']=self.clock()+1
        self.assertEqual(self.proxy.handle('bsc',req())[0],503)
        self.assertEqual(chain['blocked_until'],101)
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
    def test_invalid_json_200_fails_over(self):
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},b'<html>502</html>')
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].last_error,'invalid_json')
    def test_partial_batch_fails_over_and_preserves_backup_order(self):
        payload=[req(ident=1),req(ident=2)]
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},json.dumps([ok(p[0],'0x20')]).encode())
        status,result=self.proxy.handle('bsc',payload)
        self.assertEqual(status,200);self.assertEqual([x['id'] for x in result],[2,1])
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].last_error,'incomplete_batch')
    def test_wrong_chain_is_never_used_and_stays_disabled(self):
        self.transport.chain_ids['https://primary.example/private-key']='0x1'
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
        primary_calls=[p for u,p,t in self.transport.calls if u.startswith('https://primary.')]
        self.assertEqual([p['method'] for p in primary_calls],['eth_chainId'])
        self.assertTrue(self.proxy.chains['bsc']['endpoints'][0].chain_rejected)
        self.clock.value+=500
        self.assertFalse(self.proxy.chains['bsc']['endpoints'][0].reserve(self.clock()))
    def test_write_requests_never_forwarded(self):
        for method in ['eth_sendRawTransaction','eth_sendTransaction','personal_unlockAccount','admin_peers']:
            self.assertEqual(self.proxy.handle('bsc',req(method))[0],400)
        self.assertEqual(self.transport.calls,[])
    def test_wrong_response_id_fails_over(self):
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},json.dumps({'jsonrpc':'2.0','id':999,'result':'0x20'}).encode())
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].last_error,'wrong_response_id')
    def test_null_receipt_is_preserved(self):
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},json.dumps(ok(p,None)).encode())
        payload=req('eth_getTransactionReceipt',[HASH])
        status,result=self.proxy.handle('bsc',payload)
        self.assertEqual(status,200);self.assertIsNone(result['result'])
    def test_null_block_and_missing_result_fail_over(self):
        payload=req('eth_getBlockByNumber',['0x10',True])
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},json.dumps(ok(p,None)).encode())
        self.transport.handlers['https://backup.example/']=lambda p:(200,{},json.dumps(ok(p,{'number':'0x10','timestamp':'0x22','transactions':[]})).encode())
        self.assertEqual(self.proxy.handle('bsc',payload)[0],200)
    def test_retry_after_respected(self):
        self.transport.handlers['https://primary.example/private-key']=lambda p:(429,{'Retry-After':'42'},b'{}')
        self.proxy.handle('bsc',req())
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].disabled_until,self.clock()+42)
    def test_rpc_error_http200_fails_over(self):
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},json.dumps({'jsonrpc':'2.0','id':p['id'],'error':{'code':-32005,'message':'rate limit'}}).encode())
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
    def test_http_failure_diagnostics_exclude_secrets_and_params(self):
        body={'error':{'code':-32005,'message':'private-provider-secret','data':'secret-data'}}
        self.transport.handlers['https://primary.example/private-key']=lambda p:(403,{},json.dumps(body).encode())
        payload=[req(ident=1),req(ident=2)]
        with self.assertLogs('payment-rpc',level='WARNING') as captured:
            self.assertEqual(self.proxy.handle('bsc',payload)[0],200)
        text=' '.join(captured.output)
        for expected in ['chain=bsc','endpoint=primary','status=403','methods=eth_blockNumber','batch_size=2','rpc_codes=-32005']:
            self.assertIn(expected,text)
        for secret in ['https://','private-key','private-provider-secret','secret-data','params']:
            self.assertNotIn(secret,text)
    def test_http200_rpc_error_diagnostics(self):
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},json.dumps({'jsonrpc':'2.0','id':p['id'],'error':{'code':-32005,'message':'rate limit secret'}}).encode())
        with self.assertLogs('payment-rpc',level='WARNING') as captured:
            self.assertEqual(self.proxy.handle('bsc',req())[0],200)
        self.assertIn('status=200',captured.output[0]);self.assertIn('rpc_codes=-32005',captured.output[0])
        self.assertNotIn('secret',captured.output[0])
    def test_large_integer_batch_ids_are_exact(self):
        payload=[req(ident=2**63-1),req(ident=2**53+1)]
        status,response=self.proxy.handle('bsc',json.loads(json.dumps(payload)))
        self.assertEqual(status,200)
        self.assertEqual([r['id'] for r in json.loads(json.dumps(response))],[2**53+1,2**63-1])
    def test_http403_invalid_params_does_not_break_healthy_provider(self):
        payload=[req('eth_getBlockByNumber',['0x0',True],ident=0)]
        rejection=[{'jsonrpc':'2.0','id':0,'error':{'code':-32602,'message':'Archive requests require a personal token secret'}}]
        self.transport.handlers['https://primary.example/private-key']=lambda p:(403,{},json.dumps(rejection).encode())
        with self.assertLogs('payment-rpc',level='WARNING') as captured:
            status,response=self.proxy.handle('bsc',payload)
        self.assertEqual(status,400);self.assertIsInstance(response,list)
        self.assertEqual(response[0]['id'],0);self.assertEqual(response[0]['error']['code'],-32602)
        self.assertNotIn('result',response[0]);self.assertNotIn('secret',captured.output[0])
        endpoint=self.proxy.chains['bsc']['endpoints'][0]
        self.assertEqual(endpoint.failures,0);self.assertEqual(endpoint.disabled_until,0)
        self.assertFalse(endpoint.half_open);self.assertEqual(self.proxy.chains['bsc']['blocked_until'],0)
        self.assertEqual(self.clock.sleeps,[0.5])
        self.transport.handlers.clear()
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
        self.assertEqual(self.transport.calls[-1][0],'https://primary.example/private-key')
        self.assertFalse(any(url=='https://backup.example/' for url,_,_ in self.transport.calls))
        self.assertEqual(self.clock.sleeps,[0.5])  # Normal calls add no delay.
    def test_request_error_delay_respects_original_deadline(self):
        def reject(payload):
            self.clock.value+=4.0
            return 403,{},json.dumps({'jsonrpc':'2.0','id':payload['id'],
                'error':{'code':-32602,'message':'invalid params'}}).encode()
        self.transport.handlers['https://primary.example/private-key']=reject
        self.assertEqual(self.proxy.handle('bsc',req())[0],400)
        self.assertAlmostEqual(self.clock.sleeps[0],0.1)
        self.assertLess(self.clock.value,104.2)
        self.assertEqual(self.proxy.chains['bsc']['blocked_until'],0)
    def test_http200_method_rejected_does_not_trip_circuit(self):
        rejection={'jsonrpc':'2.0','id':1,'error':{'code':-32601,'message':'method not found'}}
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},json.dumps(rejection).encode())
        status,response=self.proxy.handle('bsc',req())
        self.assertEqual(status,400);self.assertEqual(response['error']['code'],-32601)
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].failures,0)
    def test_invalid_params_wrong_id_does_not_bypass_provider_failure(self):
        rejection={'jsonrpc':'2.0','id':999,'error':{'code':-32602,'message':'invalid params'}}
        self.transport.handlers['https://primary.example/private-key']=lambda p:(403,{},json.dumps(rejection).encode())
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].last_error,'http_error')
    def test_invalid_params_code_with_quota_message_still_fails_over(self):
        rejection={'jsonrpc':'2.0','id':1,'error':{'code':-32602,'message':'Monthly quota exceeded'}}
        self.transport.handlers['https://primary.example/private-key']=lambda p:(403,{},json.dumps(rejection).encode())
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].last_error,'quota_exhausted')
    def test_chain_verification_rejection_still_disables_untrusted_provider(self):
        rejection={'jsonrpc':'2.0','id':'chain-check','error':{'code':-32601,'message':'method not found'}}
        self.transport.chain_ids['https://primary.example/private-key']=(403,{},json.dumps(rejection).encode())
        self.assertEqual(self.proxy.handle('bsc',req())[0],200)
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].last_error,'chain_check_rejected')
    def test_healthy_calls_do_not_reprobe_chain_each_request(self):
        self.proxy.warmup()
        self.assertEqual(len(self.transport.calls),2)
        self.proxy.handle('bsc',req())
        self.proxy.handle('bsc',req())
        self.assertEqual(len(self.transport.calls),4)
    def test_health_never_contains_key_or_full_url(self):
        raw=json.dumps(self.proxy.health())
        self.assertNotIn('private-key',raw);self.assertNotIn('https://',raw)
    def test_chain_failures_are_isolated(self):
        cfg=copy.deepcopy(self.config)
        cfg['chains']['ethereum']={'chain_id':1,'endpoints':[{'name':'eth','url':'https://eth.example/'}]}
        proxy=Proxy(cfg,self.transport,self.clock,self.clock.sleep)
        self.transport.chain_ids['https://eth.example/']='0x1'
        for url in ['https://primary.example/private-key','https://backup.example/']:
            self.transport.handlers[url]=lambda p:UpstreamFailure('transport_error')
        self.assertEqual(proxy.handle('bsc',req())[0],503)
        self.assertEqual(proxy.handle('ethereum',req())[0],200)

    def test_contract_filter_is_opt_in_and_preserves_original(self):
        token='0x55d398326f99059ff775485246999027b3197955'
        payload=req('eth_getLogs',[{'fromBlock':'0x10','toBlock':'0x20','topics':[TOPIC,None,TOPIC]}])
        original=copy.deepcopy(payload)
        self.assertIs(filter_log_contracts(payload,[]),payload)
        result=filter_log_contracts(payload,[token])
        self.assertEqual(payload,original)
        self.assertEqual(result['params'][0],dict(original['params'][0],address=[token]))
    def test_existing_log_address_is_untouched(self):
        payload=req('eth_getLogs',[{'address':'0x'+'3'*40,'topics':[TOPIC]}])
        self.assertIs(filter_log_contracts(payload,['0x'+'4'*40]),payload)
    def test_batch_filter_changes_only_missing_getlogs_address(self):
        payload=[req('eth_getLogs',[{'fromBlock':'0x1','topics':[TOPIC]}],1),
                 req('eth_getBlockByNumber',['0x1',True],2),
                 req('eth_getLogs',[{'address':['0x'+'3'*40]}],3)]
        result=filter_log_contracts(payload,['0x'+'4'*40])
        self.assertEqual(result[1:],payload[1:])
        self.assertEqual(result[0]['params'][0]['address'],['0x'+'4'*40])
    def test_proxy_uses_configured_log_contracts_and_reports_health(self):
        cfg=copy.deepcopy(self.config);cfg['chains']['bsc']['log_contracts']=['0x'+'3'*40]
        proxy=Proxy(cfg,self.transport,self.clock,self.clock.sleep)
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},json.dumps(ok(p,[])).encode())
        payload=req('eth_getLogs',[{'fromBlock':'0x1','toBlock':'0x2','topics':[TOPIC]}])
        self.assertEqual(proxy.handle('bsc',payload)[0],200)
        self.assertEqual(self.transport.calls[-1][1]['params'][0]['address'],['0x'+'3'*40])
        self.assertNotIn('address',payload['params'][0])
        self.assertTrue(proxy.health()['chains']['bsc']['log_contract_filter_enabled'])
        self.assertEqual(proxy.health()['chains']['bsc']['log_contract_count'],1)

    def test_late_transport_result_is_not_accepted(self):
        def slow(payload):
            self.clock.value += 6
            return 200,{},json.dumps(ok(payload,'0x20')).encode()
        self.transport.handlers['https://primary.example/private-key']=slow
        self.assertEqual(self.proxy.handle('bsc',req())[0],503)
    def test_lowercase_retry_after_respected(self):
        self.transport.handlers['https://primary.example/private-key']=lambda p:(429,{'retry-after':'42'},b'{}')
        self.proxy.handle('bsc',req())
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].disabled_until,self.clock()+42)
    def test_malformed_method_never_raises_or_forwards(self):
        self.assertEqual(self.proxy.handle('bsc',req([]))[0],400)
        self.assertEqual(self.transport.calls,[])
    def test_contract_revert_is_preserved_without_endpoint_penalty(self):
        response={'jsonrpc':'2.0','id':1,'error':{'code':3,'message':'execution reverted','data':'0x'}}
        self.transport.handlers['https://primary.example/private-key']=lambda p:(200,{},json.dumps(response).encode())
        status,result=self.proxy.handle('bsc',req('eth_call',[{'to':'0x'+'3'*40,'data':'0x'},'latest']))
        self.assertEqual((status,result),(200,response))
        self.assertEqual(self.proxy.chains['bsc']['endpoints'][0].failures,0)


class ValidationTest(unittest.TestCase):
    def test_provider_rounded_large_id_is_rejected(self):
        request=req(ident=2**53+1)
        response=ok(request,'0x10');response['id']=int(float(request['id']))
        with self.assertRaisesRegex(UpstreamFailure,'wrong_response_id'):
            validate_response(request,response,56)
    def test_duplicate_batch_ids_rejected(self):
        with self.assertRaises(ValueError):validate_request([req(),req()])
    def test_nonfinite_and_boolean_ids_rejected(self):
        for ident in [True,float('nan'),{},[]]:
            with self.assertRaises(ValueError):validate_request(req(ident=ident))
    def test_batch_duplicate_response_rejected(self):
        with self.assertRaises(UpstreamFailure):validate_response([req(ident=1),req(ident=2)],[ok(req(ident=1),'0x10'),ok(req(ident=1),'0x10')],56)
    def test_missing_or_null_logs_rejected_but_empty_allowed(self):
        request=req('eth_getLogs',[{}])
        for response in [{'jsonrpc':'2.0','id':1},ok(request,None),ok(request,{})]:
            with self.assertRaises(UpstreamFailure):validate_response(request,response,56)
        self.assertEqual(validate_response(request,ok(request,[]),56),ok(request,[]))
    def test_realistic_transfer_passes_unchanged(self):
        request=req('eth_getLogs',[{'fromBlock':'0x82c49d3','toBlock':'0x82c49d3'}])
        transfer={'address':'0x55d398326f99059ff775485246999027b3197955','topics':[TOPIC,TOPIC,TOPIC],
                  'data':'0x'+'0'*64,'blockNumber':'0x82c49d3','transactionHash':HASH,'logIndex':'0xc0','removed':False}
        response=ok(request,[transfer])
        self.assertIs(validate_response(request,response,56),response)
    def test_config_permissions_and_loopback(self):
        with tempfile.TemporaryDirectory() as folder:
            p=Path(folder)/'config.json';p.write_text(json.dumps({'listen':'127.0.0.1'}));p.chmod(0o600)
            self.assertEqual(load_config(p)['listen'],'127.0.0.1')
            p.chmod(0o644)
            with self.assertRaises(ValueError):load_config(p)
            p.chmod(0o600);p.write_text(json.dumps({'listen':'0.0.0.0'}))
            with self.assertRaises(ValueError):load_config(p)


class TransportTest(unittest.TestCase):
    def test_wall_deadline_bounds_slow_transport(self):
        def slow(*args):
            time.sleep(0.12)
            return 200,{},b'{}'
        with mock.patch('rpc_failover._blocking_http_transport',side_effect=slow):
            started=time.monotonic()
            with self.assertRaisesRegex(UpstreamFailure,'transport_deadline'):
                http_transport('https://example.test/',req(),0.025,1000)
            self.assertLess(time.monotonic()-started,0.10)
        time.sleep(0.13)  # Let bounded daemon worker release its capacity before next test.
    def test_late_provider_cannot_accumulate_or_starve_healthy_backup(self):
        import threading
        release=threading.Event(); calls=[]
        def transport(url,*args):
            calls.append(url)
            if 'broken' in url:
                release.wait(1)
            return 200,{},b'{}'
        with mock.patch('rpc_failover._blocking_http_transport',side_effect=transport):
            try:
                with self.assertRaisesRegex(UpstreamFailure,'transport_deadline'):
                    http_transport('https://broken.example/',req(),0.015,1000)
                for _ in range(40):
                    with self.assertRaisesRegex(UpstreamFailure,'transport_still_running'):
                        http_transport('https://broken.example/',req(),0.015,1000)
                self.assertEqual(calls.count('https://broken.example/'),1)
                self.assertEqual(http_transport('https://healthy.example/',req(),0.2,1000)[0],200)
            finally:
                release.set()
        time.sleep(0.03)
    def test_truncated_chunked_body_becomes_transport_failure(self):
        response=mock.MagicMock();response.__enter__.return_value=response
        response.status=200;response.headers={}
        response.read.side_effect=http.client.IncompleteRead(b'partial',100)
        opener=mock.Mock();opener.open.return_value=response
        with mock.patch('rpc_failover.urllib.request.build_opener',return_value=opener):
            with self.assertRaisesRegex(UpstreamFailure,'transport_error'):
                _blocking_http_transport('https://example.test/',req(),1,1000)
    def test_bad_status_line_becomes_transport_failure(self):
        opener=mock.Mock();opener.open.side_effect=http.client.BadStatusLine('bad')
        with mock.patch('rpc_failover.urllib.request.build_opener',return_value=opener):
            with self.assertRaisesRegex(UpstreamFailure,'transport_error'):
                _blocking_http_transport('https://example.test/',req(),1,1000)
    def test_saturation_closes_without_empty_error_body(self):
        server=object.__new__(BoundedHTTPServer)
        server.slots=mock.Mock();server.slots.acquire.return_value=False
        server.shutdown_request=mock.Mock();request=mock.Mock()
        server.process_request(request,('127.0.0.1',1234))
        server.shutdown_request.assert_called_once_with(request)
        request.sendall.assert_not_called()


if __name__=='__main__':unittest.main()
