#!/usr/bin/env python3
"""Loopback-only, read-only EVM JSON-RPC failover for payment scanners."""
import argparse
import concurrent.futures
import copy
import datetime
import email.utils
import http.server
import http.client
import ipaddress
import json
import logging
import math
import os
import re
import signal
import socket
import stat
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, field

LOG = logging.getLogger('payment-rpc')
METHODS = frozenset(('eth_chainId', 'eth_blockNumber', 'eth_getBlockByNumber',
                     'eth_getLogs', 'eth_getTransactionReceipt', 'eth_call'))
HEX = re.compile(r'^0x[0-9a-fA-F]+$')
DATA = re.compile(r'^0x(?:[0-9a-fA-F]{2})*$')
HASH = re.compile(r'^0x[0-9a-fA-F]{64}$')
ADDRESS = re.compile(r'^0x[0-9a-fA-F]{40}$')


def decode_json(raw):
    return json.loads(raw, parse_constant=lambda value: (_ for _ in ()).throw(ValueError('nonfinite JSON')))


def id_key(value):
    if value is None or isinstance(value, str) or type(value) is int:
        return (type(value).__name__, value)
    if type(value) is float and math.isfinite(value):
        return ('number', value)
    raise ValueError('invalid request id')


def validate_request(payload, max_batch=50):
    batch = isinstance(payload, list)
    items = payload if batch else [payload]
    if not items or len(items) > max_batch:
        raise ValueError('invalid batch size')
    seen = set()
    for item in items:
        if not isinstance(item, dict) or item.get('jsonrpc') != '2.0' or 'id' not in item:
            raise ValueError('JSON-RPC 2.0 requests with ids are required')
        key = id_key(item['id'])
        if key in seen:
            raise ValueError('duplicate request ids')
        seen.add(key)
        if not isinstance(item.get('method'), str) or item['method'] not in METHODS:
            raise ValueError('method is not permitted')
        params = item.get('params', [])
        if not isinstance(params, list):
            raise ValueError('positional params are required')
        method = item['method']
        if method in ('eth_chainId', 'eth_blockNumber') and params:
            raise ValueError('unexpected params')
        if method == 'eth_getBlockByNumber':
            if len(params) != 2 or not isinstance(params[0], str) or type(params[1]) is not bool:
                raise ValueError('invalid block params')
            if not HEX.fullmatch(params[0]) and params[0] not in ('latest', 'earliest', 'pending', 'safe', 'finalized'):
                raise ValueError('invalid block tag')
        if method == 'eth_getLogs' and (len(params) != 1 or not isinstance(params[0], dict)):
            raise ValueError('invalid log filter')
        if method == 'eth_getTransactionReceipt' and (len(params) != 1 or not isinstance(params[0], str) or not HASH.fullmatch(params[0])):
            raise ValueError('invalid transaction hash')
        if method == 'eth_call' and (not 1 <= len(params) <= 3 or not isinstance(params[0], dict)):
            raise ValueError('invalid call params')
    return items


def filter_log_contracts(payload, contracts):
    """Opt-in BEP scanner optimization; only fills a missing log address filter.

    Never add recipient topics, modify existing address filters, or alter native calls.
    Operators must include ALL token contracts supported by their gateway for this chain.
    """
    if not contracts:
        return payload
    items = payload if isinstance(payload, list) else [payload]
    if not any(isinstance(item, dict) and item.get('method') == 'eth_getLogs'
               and item.get('params') and 'address' not in item['params'][0] for item in items):
        return payload
    result = copy.deepcopy(payload)
    for item in result if isinstance(result, list) else [result]:
        if item.get('method') == 'eth_getLogs' and 'address' not in item['params'][0]:
            item['params'][0]['address'] = list(contracts)
    return result


class UpstreamFailure(Exception):
    def __init__(self, kind, retry_after=0, http_status=None, rpc_codes=(), request_error_code=None):
        super().__init__(kind)
        self.kind = kind
        self.retry_after = retry_after
        self.http_status = http_status
        self.rpc_codes = rpc_codes
        self.methods = ()
        self.batch_size = 0
        self.request_error_code = request_error_code


def safe_rpc_codes(response):
    """Return only bounded integer error codes, never provider text or data."""
    items = response if isinstance(response, list) else [response]
    codes = set()
    for item in items:
        error = item.get('error') if isinstance(item, dict) else None
        code = error.get('code') if isinstance(error, dict) else None
        if type(code) is int and -(2 ** 31) <= code < 2 ** 31:
            codes.add(code)
    return tuple(sorted(codes))


def deterministic_request_error(payload, response):
    """Invalid RPC method/params are not evidence the provider is unavailable.

    Require a complete response with matching IDs; malformed provider responses
    must still take the provider-failure path. Never return an empty scan result.
    """
    items = response if isinstance(response, list) else [response]
    requests = payload if isinstance(payload, list) else [payload]
    if isinstance(payload, list) != isinstance(response, list) or len(items) != len(requests):
        return None
    expected_ids = {id_key(item['id']) for item in requests}
    seen = set()
    codes = []
    for item in items:
        if not isinstance(item, dict) or item.get('jsonrpc') != '2.0' or 'result' in item:
            return None
        try:
            key = id_key(item['id'])
        except (KeyError, ValueError):
            return None
        if key not in expected_ids or key in seen:
            return None
        seen.add(key)
        error = item.get('error')
        if not isinstance(error, dict) or type(error.get('code')) is not int or error['code'] not in (-32601, -32602):
            return None
        message = str(error.get('message', '')).lower()
        if any(word in message for word in ('quota', 'capacity', 'rate limit', 'rate-limit', 'ratelimit',
                                           'too many', 'throttl', 'monthly', 'credit', 'budget')):
            return None
        codes.append(error['code'])
    return codes[0] if codes else None


def hex_quantity(value):
    return isinstance(value, str) and bool(HEX.fullmatch(value))


def validate_log(item):
    return (isinstance(item, dict) and isinstance(item.get('address'), str)
            and ADDRESS.fullmatch(item['address']) and hex_quantity(item.get('blockNumber'))
            and isinstance(item.get('transactionHash'), str) and HASH.fullmatch(item['transactionHash'])
            and hex_quantity(item.get('logIndex')) and isinstance(item.get('topics'), list)
            and all(isinstance(t, str) and HASH.fullmatch(t) for t in item['topics'])
            and isinstance(item.get('data'), str) and DATA.fullmatch(item['data'])
            and item.get('removed', False) is False)


def validate_result(request, result, chain_id):
    method = request['method']
    params = request.get('params', [])
    if method == 'eth_chainId':
        if not hex_quantity(result) or int(result, 16) != chain_id:
            raise UpstreamFailure('wrong_chain')
    elif method == 'eth_blockNumber':
        if not hex_quantity(result) or int(result, 16) <= 0:
            raise UpstreamFailure('invalid_head')
    elif method == 'eth_getBlockByNumber':
        if not isinstance(result, dict) or not hex_quantity(result.get('number')) or not hex_quantity(result.get('timestamp')):
            raise UpstreamFailure('missing_block')
        if HEX.fullmatch(params[0]) and int(params[0], 16) != int(result['number'], 16):
            raise UpstreamFailure('wrong_block')
        if not isinstance(result.get('transactions'), list):
            raise UpstreamFailure('invalid_block_transactions')
    elif method == 'eth_getLogs':
        if not isinstance(result, list) or not all(validate_log(item) for item in result):
            raise UpstreamFailure('invalid_logs')
    elif method == 'eth_getTransactionReceipt':
        if result is None:  # A transaction can legitimately be pending or unknown.
            return
        if (not isinstance(result, dict) or result.get('status') not in ('0x0', '0x1')
                or not hex_quantity(result.get('blockNumber'))
                or not isinstance(result.get('transactionHash'), str)
                or result['transactionHash'].lower() != params[0].lower()
                or not isinstance(result.get('logs'), list)
                or not all(validate_log(item) for item in result['logs'])):
            raise UpstreamFailure('invalid_receipt')
    elif method == 'eth_call':
        if not isinstance(result, str) or not DATA.fullmatch(result):
            raise UpstreamFailure('invalid_call_result')


def validate_response(payload, response, chain_id):
    requests = payload if isinstance(payload, list) else [payload]
    if isinstance(payload, list) != isinstance(response, list):
        raise UpstreamFailure('invalid_response_shape')
    responses = response if isinstance(response, list) else [response]
    if len(responses) != len(requests):
        raise UpstreamFailure('incomplete_batch')
    by_id = {id_key(item['id']): item for item in requests}
    seen = set()
    for item in responses:
        if not isinstance(item, dict) or item.get('jsonrpc') != '2.0' or 'id' not in item:
            raise UpstreamFailure('invalid_rpc_response')
        try:
            key = id_key(item['id'])
        except ValueError:
            raise UpstreamFailure('invalid_response_id') from None
        if key not in by_id or key in seen:
            raise UpstreamFailure('wrong_response_id')
        seen.add(key)
        if 'error' in item:
            if 'result' in item:
                raise UpstreamFailure('ambiguous_rpc_response')
            error = item['error']
            message = str(error.get('message', '')).lower() if isinstance(error, dict) else ''
            code = error.get('code') if isinstance(error, dict) else None
            # A contract revert is a valid read-call outcome, not node unavailability.
            if by_id[key]['method'] == 'eth_call' and (code == 3 or message.startswith('execution reverted')):
                continue
            if 'monthly capacity' in message or 'monthly quota' in message:
                raise UpstreamFailure('quota_exhausted')
            if code == 429 or 'rate limit' in message or 'too many requests' in message:
                raise UpstreamFailure('rate_limited')
            raise UpstreamFailure('rpc_error')
        if 'result' not in item:
            raise UpstreamFailure('missing_result')
        validate_result(by_id[key], item['result'], chain_id)
    return response  # Do not rewrite successful responses or request ordering.


def retry_after_seconds(headers):
    value = next((v for k, v in headers.items() if k.lower() == 'retry-after'), '')
    try:
        return max(0.0, min(300.0, float(value)))
    except (ValueError, TypeError):
        try:
            stamp = email.utils.parsedate_to_datetime(value)
            return max(0.0, min(300.0, (stamp - datetime.datetime.now(datetime.timezone.utc)).total_seconds()))
        except (ValueError, TypeError, OverflowError):
            return 0.0


def _blocking_http_transport(url, payload, timeout, max_response_bytes):
    raw = json.dumps(payload, separators=(',', ':'), allow_nan=False).encode()
    request = urllib.request.Request(url, data=raw, headers={
        'Content-Type': 'application/json', 'Accept': 'application/json',
        'User-Agent': 'PaymentRPCFailover/1.0'})
    # Do not inherit HTTP_PROXY or follow redirects that could send a private RPC key elsewhere.
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, req, fp, code, msg, headers, newurl):
            return None
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    try:
        response = opener.open(request, timeout=timeout)
    except urllib.error.HTTPError as error:
        response = error
    except (urllib.error.URLError, TimeoutError, socket.timeout, OSError, http.client.HTTPException):
        raise UpstreamFailure('transport_error') from None
    try:
        with response:
            status = response.status
            headers = dict(response.headers.items())
            body = response.read(max_response_bytes + 1)
    except (TimeoutError, socket.timeout, OSError, http.client.HTTPException):
        raise UpstreamFailure('transport_error') from None
    if len(body) > max_response_bytes:
        raise UpstreamFailure('response_too_large')
    return status, headers, body


# Socket timeouts alone do not bound DNS/header/slow-stream wall time. Bound daemon
# transports PER endpoint, so a broken provider cannot exhaust a healthy backup's
# capacity. A timed-out unfinished transport blocks new transports to that endpoint
# until it exits. Config permits at most 16 endpoints, four workers each.
TRANSPORT_STATES = {}
TRANSPORT_STATES_LOCK = threading.Lock()


def http_transport(url, payload, timeout, max_response_bytes):
    with TRANSPORT_STATES_LOCK:
        state = TRANSPORT_STATES.setdefault(url, {'lock': threading.Lock(), 'active': {}})
    done = threading.Event()
    outcome = {}
    record = {'timed_out': False}
    token = object()
    with state['lock']:
        if any(item['timed_out'] for item in state['active'].values()):
            raise UpstreamFailure('transport_still_running')
        if len(state['active']) >= 4:
            raise UpstreamFailure('endpoint_capacity')
        state['active'][token] = record
    def work():
        try:
            outcome['value'] = _blocking_http_transport(url, payload, timeout, max_response_bytes)
        except UpstreamFailure as error:
            outcome['error'] = error
        except Exception:
            outcome['error'] = UpstreamFailure('transport_error')
        finally:
            with state['lock']:
                state['active'].pop(token, None)
            done.set()
    try:
        threading.Thread(target=work, daemon=True, name='rpc-transport').start()
    except RuntimeError:
        with state['lock']:
            state['active'].pop(token, None)
        raise UpstreamFailure('endpoint_capacity') from None
    if not done.wait(timeout):
        with state['lock']:
            if token in state['active']:
                record['timed_out'] = True
        raise UpstreamFailure('transport_deadline')
    if 'error' in outcome:
        raise outcome['error']
    return outcome['value']


@dataclass
class Endpoint:
    name: str
    url: str
    failures: int = 0
    disabled_until: float = 0.0
    checked_until: float = 0.0
    half_open: bool = False
    last_error: str = ''
    chain_rejected: bool = False
    lock: threading.Lock = field(default_factory=threading.Lock)
    check_lock: threading.Lock = field(default_factory=threading.Lock)

    def reserve(self, now):
        with self.lock:
            if self.chain_rejected or self.disabled_until > now or self.half_open:
                return False
            if self.failures:
                self.half_open = True
            return True


class Proxy:
    def __init__(self, config, transport=http_transport, clock=time.monotonic, sleeper=time.sleep):
        self.config, self.transport, self.clock, self.sleep = config, transport, clock, sleeper
        self.timeout = float(config.get('timeout_seconds', 1.5))
        self.budget = float(config.get('request_budget_seconds', 4.2))
        self.base_cooldown = float(config.get('endpoint_cooldown_seconds', 5))
        self.max_cooldown = float(config.get('max_cooldown_seconds', 300))
        self.backoff = float(config.get('all_failed_backoff_seconds', 1.5))
        self.max_attempts = int(config.get('max_endpoint_attempts', 2))
        self.max_response = int(config.get('max_response_bytes', 16777216))
        self.max_batch = int(config.get('max_batch', 50))
        if not (0.1 <= self.timeout <= 15 and 0.1 <= self.budget <= 20 and 0 <= self.backoff <= 3 and 1 <= self.max_attempts <= 4):
            raise ValueError('invalid timeout or retry configuration')
        if not isinstance(config.get('chains'), dict) or not config['chains']:
            raise ValueError('at least one chain is required')
        if not 1 <= int(config.get('max_concurrency', 12)) <= 64:
            raise ValueError('invalid concurrency bound')
        if sum(len(c.get('endpoints', [])) for c in config['chains'].values()) > 16:
            raise ValueError('too many configured endpoints')
        self.chains = {}
        self.lock = threading.Lock()
        for name, chain in config['chains'].items():
            if not re.fullmatch(r'[a-z0-9_-]+', name):
                raise ValueError('invalid chain name')
            chain_id = chain['chain_id']
            if type(chain_id) is not int or chain_id <= 0:
                raise ValueError('invalid chain id')
            endpoints = []
            for item in chain['endpoints']:
                url = item['url']; parsed = urllib.parse.urlsplit(url)
                if parsed.scheme != 'https' or not parsed.hostname or parsed.username or parsed.password:
                    raise ValueError('endpoint must be an HTTPS URL without userinfo')
                endpoint_name = item.get('name', parsed.hostname)
                if not re.fullmatch(r'[A-Za-z0-9_.-]+', endpoint_name):
                    raise ValueError('invalid endpoint name')
                endpoints.append(Endpoint(endpoint_name, url))
            if not endpoints:
                raise ValueError('chain has no endpoints')
            contracts = chain.get('log_contracts', [])
            if not isinstance(contracts, list) or not all(isinstance(c, str) and ADDRESS.fullmatch(c) for c in contracts):
                raise ValueError('invalid log contract allowlist')
            contracts = list(dict.fromkeys(c.lower() for c in contracts))
            self.chains[name] = dict(chain_id=chain_id, endpoints=endpoints, preferred=0, blocked_until=0.0, log_contracts=contracts)

    def _fetch(self, endpoint, payload, chain_id, deadline, contracts=None):
        try:
            return self._fetch_inner(endpoint, payload, chain_id, deadline, contracts)
        except UpstreamFailure as error:
            items = payload if isinstance(payload, list) else [payload]
            error.methods = tuple(sorted({item['method'] for item in items
                                          if item.get('method') in METHODS}))
            error.batch_size = len(items)
            raise

    def _fetch_inner(self, endpoint, payload, chain_id, deadline, contracts=None):
        remaining = deadline - self.clock()
        if remaining <= 0.05:
            raise UpstreamFailure('request_budget_exhausted')
        outbound = filter_log_contracts(payload, contracts or [])
        status, headers, raw = self.transport(endpoint.url, outbound, min(self.timeout, remaining), self.max_response)
        if self.clock() > deadline:
            raise UpstreamFailure('request_budget_exhausted')
        if status != 200:
            reason = 'rate_limited' if status == 429 else 'http_error'
            rpc_codes = ()
            try:
                decoded = decode_json(raw)
                rpc_codes = safe_rpc_codes(decoded)
                request_code = deterministic_request_error(payload, decoded) if status != 429 else None
                if request_code is not None:
                    raise UpstreamFailure('request_rejected', http_status=status,
                                          rpc_codes=rpc_codes, request_error_code=request_code)
                errors = decoded if isinstance(decoded, list) else [decoded]
                if any('monthly' in str(item.get('error', {}).get('message', '')).lower() for item in errors if isinstance(item, dict)):
                    reason = 'quota_exhausted'
            except (ValueError, TypeError, AttributeError):
                pass
            raise UpstreamFailure(reason, retry_after_seconds(headers), status, rpc_codes)
        try:
            decoded = decode_json(raw)
        except (ValueError, UnicodeDecodeError):
            raise UpstreamFailure('invalid_json', http_status=status) from None
        try:
            result = validate_response(payload, decoded, chain_id)
        except UpstreamFailure as error:
            error.http_status = status
            error.rpc_codes = safe_rpc_codes(decoded)
            if error.kind == 'rpc_error':
                error.request_error_code = deterministic_request_error(payload, decoded)
                if error.request_error_code is not None:
                    error.kind = 'request_rejected'
            raise
        if self.clock() > deadline:
            raise UpstreamFailure('request_budget_exhausted')
        return result

    def _check_chain(self, endpoint, chain_id, deadline):
        if endpoint.checked_until > self.clock():
            return
        remaining = max(0, deadline - self.clock())
        if not endpoint.check_lock.acquire(timeout=remaining):
            raise UpstreamFailure('request_budget_exhausted')
        try:
            if endpoint.checked_until <= self.clock():
                payload = {'jsonrpc': '2.0', 'id': 'chain-check', 'method': 'eth_chainId', 'params': []}
                try:
                    self._fetch(endpoint, payload, chain_id, deadline)
                except UpstreamFailure as error:
                    if error.request_error_code is not None:
                        # This internally generated request is required to trust
                        # the provider; rejection cannot be blamed on the caller.
                        error.request_error_code = None
                        error.kind = 'chain_check_rejected'
                    raise
                endpoint.checked_until = self.clock() + 300
        finally:
            endpoint.check_lock.release()

    def _fail(self, name, endpoint, error):
        if error.kind == 'endpoint_capacity':
            # Local per-provider backpressure is not evidence of an unhealthy node.
            with endpoint.lock:
                endpoint.half_open = False
            return
        with endpoint.lock:
            endpoint.failures += 1
            delay = min(self.max_cooldown, self.base_cooldown * (2 ** min(endpoint.failures - 1, 10)))
            if error.kind == 'quota_exhausted':
                delay = self.max_cooldown
            delay = max(delay, min(self.max_cooldown, error.retry_after))
            endpoint.disabled_until = self.clock() + delay
            endpoint.half_open = False
            endpoint.last_error = error.kind
            if error.kind == 'wrong_chain':
                endpoint.chain_rejected = True
            failures = endpoint.failures
        LOG.warning('rpc_failure chain=%s endpoint=%s reason=%s status=%s methods=%s '
                    'batch_size=%d rpc_codes=%s cooldown=%.1f failures=%d',
                    name, endpoint.name, error.kind, error.http_status if error.http_status is not None else '-',
                    ','.join(error.methods) or '-', error.batch_size,
                    ','.join(str(code) for code in error.rpc_codes) or '-', delay, failures)

    def _success(self, endpoint):
        with endpoint.lock:
            endpoint.failures = 0
            endpoint.disabled_until = 0
            endpoint.half_open = False
            endpoint.last_error = ''

    def warmup(self):
        def check(pair):
            name, endpoint = pair
            try:
                self._check_chain(endpoint, self.chains[name]['chain_id'], self.clock() + self.budget)
                self._success(endpoint)
            except UpstreamFailure as error:
                self._fail(name, endpoint, error)
        pairs = [(name, e) for name, chain in self.chains.items() for e in chain['endpoints']]
        with concurrent.futures.ThreadPoolExecutor(max_workers=min(6, len(pairs))) as executor:
            list(executor.map(check, pairs))

    def _unavailable(self, payload, started, chain, extend=True):
        if extend:
            with self.lock:
                chain['blocked_until'] = max(chain['blocked_until'], self.clock() + self.backoff)
        remaining = max(0, self.budget - (self.clock() - started) - 0.1)
        self.sleep(min(self.backoff, remaining))
        return 503, rpc_error(payload, -32002, 'RPC providers temporarily unavailable; retry with backoff')

    def handle(self, name, payload):
        if name not in self.chains:
            return 404, rpc_error(payload, -32601, 'Unknown chain')
        try:
            validate_request(payload, self.max_batch)
        except ValueError as error:
            return 400, rpc_error(payload, -32600, str(error))
        started = self.clock(); deadline = started + self.budget
        chain = self.chains[name]
        with self.lock:
            blocked = chain['blocked_until'] > started
            preferred = chain['preferred']
        if blocked:
            return self._unavailable(payload, started, chain, extend=False)
        endpoints = chain['endpoints']
        indices = list(range(preferred, len(endpoints))) + list(range(preferred))
        attempted = 0
        for index in indices:
            endpoint = endpoints[index]
            if not endpoint.reserve(self.clock()):
                continue
            attempted += 1
            try:
                self._check_chain(endpoint, chain['chain_id'], deadline)
                response = self._fetch(endpoint, payload, chain['chain_id'], deadline, chain['log_contracts'])
                self._success(endpoint)
                with self.lock:
                    chain['preferred'] = index
                    chain['blocked_until'] = 0
                return 200, response
            except UpstreamFailure as error:
                if error.request_error_code is not None:
                    # Preserve provider health and chain availability. The caller
                    # must fix/retry the rejected request; it is never empty success.
                    with endpoint.lock:
                        endpoint.half_open = False
                    LOG.warning('rpc_request_rejected chain=%s endpoint=%s reason=request_rejected '
                                'status=%s methods=%s batch_size=%d rpc_codes=%s',
                                name, endpoint.name, error.http_status,
                                ','.join(error.methods) or '-', error.batch_size,
                                ','.join(str(code) for code in error.rpc_codes) or '-')
                    # Legacy scanners immediately requeue rejected requests.
                    # Pace only this response; do not block unrelated chain work.
                    self.sleep(min(0.5, max(0.0, deadline - self.clock() - 0.1)))
                    return 400, rpc_error(payload, error.request_error_code,
                                          'RPC provider rejected the request method or parameters')
                self._fail(name, endpoint, error)
            if attempted >= self.max_attempts or self.clock() + 0.05 >= deadline:
                break
        return self._unavailable(payload, started, chain)

    def health(self):
        now = self.clock(); result = {}
        for name, chain in self.chains.items():
            endpoints = []
            for endpoint in chain['endpoints']:
                with endpoint.lock:
                    endpoints.append(dict(name=endpoint.name, host=urllib.parse.urlsplit(endpoint.url).hostname,
                        chain_verified=endpoint.checked_until > now, failures=endpoint.failures,
                        cooldown_seconds=round(max(0, endpoint.disabled_until - now), 2),
                        last_error=endpoint.last_error, wrong_chain=endpoint.chain_rejected))
            result[name] = dict(chain_id=chain['chain_id'], endpoints=endpoints,
                               log_contract_filter_enabled=bool(chain['log_contracts']), log_contract_count=len(chain['log_contracts']),
                               ready=any(e['chain_verified'] and not e['wrong_chain'] and not e['cooldown_seconds'] for e in endpoints))
        return {'status': 'ok' if all(c['ready'] for c in result.values()) else 'degraded', 'chains': result}


def rpc_error(payload, code, message):
    def item_error(item):
        ident = item.get('id') if isinstance(item, dict) else None
        try:
            id_key(ident)
        except ValueError:
            ident = None
        return {'jsonrpc': '2.0', 'id': ident, 'error': {'code': code, 'message': message}}
    return [item_error(item) for item in payload] if isinstance(payload, list) and payload else item_error(payload)


class BoundedHTTPServer(http.server.ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True
    def __init__(self, address, handler, proxy):
        self.proxy = proxy
        self.slots = threading.BoundedSemaphore(int(proxy.config.get('max_concurrency', 12)))
        super().__init__(address, handler)
    def process_request(self, request, client_address):
        if not self.slots.acquire(timeout=0.15):
            # Old BEP scanners can mistake an empty HTTP error body for empty results.
            # Close without a response, forcing their transport-error retry path.
            self.shutdown_request(request)
            return
        try:
            super().process_request(request, client_address)
        except BaseException:
            self.slots.release()
            raise
    def process_request_thread(self, request, client_address):
        try:
            super().process_request_thread(request, client_address)
        finally:
            self.slots.release()
    def handle_error(self, request, client_address):
        LOG.warning('client_connection_failed')  # Never print request or endpoint exceptions.


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    server_version = 'PaymentRPC/1.0'
    def setup(self):
        super().setup()
        self.connection.settimeout(6)
    def log_message(self, *args):
        pass
    def send_json(self, status, data):
        raw = json.dumps(data, separators=(',', ':'), allow_nan=False).encode()
        self.send_response(status)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(raw)))
        self.send_header('Connection', 'close')
        if status == 503:
            self.send_header('Retry-After', '2')
        self.end_headers()
        self.wfile.write(raw)
        self.close_connection = True
    def do_GET(self):
        if self.path == '/health':
            self.send_json(200, self.server.proxy.health())
        else:
            self.send_json(404, {'error': 'not found'})
    def do_POST(self):
        if self.headers.get('Transfer-Encoding'):
            self.send_json(400, rpc_error(None, -32600, 'Content-Length is required'))
            return
        try:
            length = int(self.headers.get('Content-Length', '0'))
        except ValueError:
            length = 0
        limit = int(self.server.proxy.config.get('max_body_bytes', 1048576))
        if not 0 < length <= limit:
            self.send_json(413, rpc_error(None, -32600, 'Invalid request body size'))
            return
        try:
            raw = self.rfile.read(length)
            if len(raw) != length:
                raise ValueError('incomplete body')
            payload = decode_json(raw)
        except (ValueError, UnicodeDecodeError, TimeoutError, OSError):
            self.send_json(400, rpc_error(None, -32700, 'Invalid JSON'))
            return
        status, response = self.server.proxy.handle(self.path.removeprefix('/'), payload)
        self.send_json(status, response)


def load_config(path):
    info = os.stat(path)
    if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077:
        raise ValueError('configuration must be a regular file with mode 0600')
    with open(path, encoding='utf-8') as file:
        config = decode_json(file.read())
    address = config.get('listen', '127.0.0.1')
    if not ipaddress.ip_address(address).is_loopback:
        raise ValueError('listener must be loopback only')
    if not 1 <= int(config.get('port', 18081)) <= 65535:
        raise ValueError('invalid port')
    return config


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--config', required=True)
    parser.add_argument('--check-config', action='store_true')
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format='%(asctime)s %(levelname)s %(message)s')
    config = load_config(args.config)
    proxy = Proxy(config)
    if args.check_config:
        print(json.dumps({'valid': True, 'chains': sorted(proxy.chains)}))
        return
    proxy.warmup()
    server = BoundedHTTPServer((config.get('listen', '127.0.0.1'), int(config.get('port', 18081))), Handler, proxy)
    def stop(_signum, _frame):
        threading.Thread(target=server.shutdown, daemon=True).start()
    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    LOG.info('proxy_started chains=%s port=%s', ','.join(sorted(proxy.chains)), server.server_port)
    try:
        server.serve_forever(poll_interval=0.25)
    finally:
        server.server_close()


if __name__ == '__main__':
    main()
