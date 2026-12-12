// Presentation only. The gateway owns the amounts, QR, order state and all requests.
(() => {
  'use strict';
  const byId = id => document.getElementById(id);
  const root = document.documentElement;
  const stage = byId('paymentStage');
  const dialog = byId('dialog');
  const menu = byId('languages');
  const visible = id => {
    const elem = byId(id);
    return !!elem && elem.style.display !== 'none' && !elem.hidden;
  };
  const labels = {
    checkout:['收银台','Checkout'], help:['支付帮助','Payment help'],
    due:['应付金额','Amount due'], waiting:['等待付款','Awaiting payment'],
    orderTotal:['订单金额','Order total'], left:['剩余时间','Time left'],
    network:['转账网络','Network'], scan:['使用钱包扫码支付','Scan with your wallet'],
    copy:['复制收款地址','Copy address'], query:['查询支付状态','Check status'],
    reselect:['重新选择付款网络','Change payment network'], order:['商户订单号','Order ID'],
    contact:['联系商户','Contact merchant'], retry:['重新加载','Reload'],
    loading:['正在读取订单…','Loading order…'], slow:['暂未获取到订单，请重新加载或返回商户核对。','Order unavailable. Reload or check with the merchant.'],
    more:['点击放大收款二维码','Enlarge payment QR code'], copyOrder:['复制订单号','Copy order ID'],
    copyAmount:['复制金额','Copy amount'], close:['关闭','Close'], language:['切换语言','Change language'],
    copied:['订单号已复制','Order ID copied'], manual:['请选中订单号并手动复制','Select and copy the order ID manually'],
    caution:['请核对转账网络和应付金额。','Check the network and the amount due.'],
    networkHelp:['请在钱包中选择页面所示的转账网络，并核对收款地址和应付金额。不要把订单金额当作应付数量。',
      'Match the network, recipient address and amount due with your wallet. The order total can differ from the amount due.'],
    afterHelp:['付款后本页会自动查单。若已转账但状态尚未更新，请勿重复付款。请保存交易哈希及商户订单号，联系商户核对。',
      'This page checks the payment automatically. If you have sent funds, do not pay twice. Keep the transaction hash and order ID for merchant support.'],
    lateHelp:['订单过期后请停止向原地址转账。','Do not send funds to the old address after expiry.']
  };
  const en = () => root.lang.toLowerCase().startsWith('en');
  const t = key => labels[key][en() ? 1 : 0];
  const setText = (id, value) => {
    const node = byId(id);
    if (node.textContent !== value) node.textContent = value;
  };
  const chainAliases = {
    bsc: ['bsc','BNB Smart Chain (BSC)','BEP20'],
    tron: ['tron','Tron','TRC20'],
    ethereum: ['ethereum','Ethereum','ERC20'],
    polygon: ['polygon','Polygon','']
  };
  let rawNetwork = '', currency = '', quantity = '', chain = '';
  function network() {
    const field = byId('payNetworkQ');
    const value = field.textContent.trim();
    if (value !== chain && value !== '--') rawNetwork = value.split('·').pop().trim();
    const slug = rawNetwork.toLowerCase().replace(/[^a-z0-9]/g,'');
    const key = ({bep20:'bsc',bnbsmartchain:'bsc',binancesmartchain:'bsc',bnbsmartchainbsc:'bsc',
      trx:'tron',trc20:'tron',eth:'ethereum',erc20:'ethereum',matic:'polygon'})[slug] || slug;
    const known = Object.prototype.hasOwnProperty.call(chainAliases,key) ? chainAliases[key] : null;
    chain = known ? known[1] : rawNetwork;
    stage.dataset.chain = known ? known[0] : '';
    const tag = known && currency === 'USDT' ? known[2] : '';
    const icon = byId('chainIcon');
    if (known) {
      const path = '/checkout/official/assets/web3icons/network/' + known[0] + '.svg';
      if (icon.getAttribute('src') !== path) {
        icon.hidden = false;
        icon.onerror = () => { icon.hidden = true; };
        icon.src = path;
      }
    } else icon.hidden = true;
    setText('payNetworkQ',chain || '—');
    byId('chainTag').hidden = !tag;
    setText('chainTag',tag);
  }
  function amount() {
    const field = byId('payAmountQ');
    // Use the exact decimal string as rendered by checkout.js. Never parse as a float.
    const value = field.textContent.trim();
    const match = value.match(/^(\S+)\s+([A-Za-z0-9._-]+)$/);
    quantity = value;
    currency = match ? match[2] : '';
    stage.dataset.currency = currency;
    if (match && !field.querySelector('.unit')) {
      const unit = document.createElement('span');
      unit.className = 'unit';
      unit.textContent = currency;
      field.replaceChildren(match[1] + ' ', unit);
      field.className = match[1].length > 10 ? 'long' : match[1].length > 6 ? 'medium' : '';
    }
  }
  function details() {
    if (!visible('paymentStage')) return;
    amount();
    network();
    const addr = byId('walletAddress').textContent.trim();
    if (addr.length > 30 && !byId('walletAddress').querySelector('wbr')) {
      const mid = Math.ceil(addr.length / 2);
      byId('walletAddress').replaceChildren(addr.slice(0,mid),document.createElement('wbr'),addr.slice(mid));
    }
    const valid = !!addr && addr !== '--' && !!chain && chain !== '—' && !!currency && !quantity.startsWith('--');
    const tip = byId('notice');
    tip.replaceChildren();
    if (valid) {
      const name = document.createElement('b');
      const total = document.createElement('b');
      const tag = byId('chainTag').textContent;
      name.textContent = tag || chain;
      total.textContent = quantity;
      if (en()) tip.append('Use the ',name,' network. The recipient must receive exactly ',total,'.');
      else tip.append('请使用 ',name,' 网络，确保实际到账金额为 ',total,'。');
    } else tip.textContent = t('caution');
    byId('copyAddressBtn').disabled = !valid;
    byId('copyAmountQBtn').disabled = !valid;
    byId('zoom').hidden = !valid;
    document.querySelector('.caption').hidden = !valid;
    byId('zoom').disabled = !valid;
    byId('checkoutLoading').hidden = true;
  }
  function localize() {
    document.querySelectorAll('[data-t]').forEach(el => {el.textContent=t(el.dataset.t);});
    setText('locale',en()?'English':'简体中文');
    setText('retryLoad',t('retry'));
    setText('loadingText',byId('retryLoad').hidden?t('loading'):t('slow'));
    const names = {lang:'language',closeDialog:'close',copyAmountQBtn:'copyAmount',zoom:'more',copyOrder:'copyOrder'};
    for (const [id,k] of Object.entries(names)) byId(id).setAttribute('aria-label', t(k));
    menu.querySelectorAll('button').forEach(el => el.classList.toggle('current',el.dataset.lang===(en()?'en':'zh')));
    details();
  }
  function syncOverlay() {
    // A receipt can arrive after the countdown. Prefer the provider's final result.
    const overlay = visible('successModal') ? 'paid' : visible('canceledModal') ? 'canceled'
      : visible('confirmingModal') ? 'confirming' : visible('timeoutModal') ? 'timeout' : 'none';
    if (root.dataset.overlay !== overlay) root.dataset.overlay = overlay;
    if (overlay !== 'none' || !visible('paymentStage')) {
      if (dialog.open) dialog.close();
      closeMenu();
    }
    byId('checkoutLoading').hidden = visible('selectionStage') || visible('paymentStage') || overlay !== 'none';
  }
  function closeMenu() { menu.hidden=true; byId('lang').setAttribute('aria-expanded','false'); }
  byId('lang').addEventListener('click',() => {
    menu.hidden=!menu.hidden;
    byId('lang').setAttribute('aria-expanded',String(!menu.hidden));
  });
  menu.addEventListener('click',e => {
    const button=e.target.closest('[data-lang]');
    if (button && window.Payment) window.Payment.switchLang(button.dataset.lang);
    closeMenu();
  });
  document.addEventListener('keydown',ev=>{if(ev.key==='Escape')closeMenu();});
  document.addEventListener('click',ev=>{if(!ev.target.closest('.menuWrap'))closeMenu();});
  function openDialog(zoom) {
    if (root.dataset.overlay !== 'none' || !visible('paymentStage')) return;
    const content = byId('modalContent');
    content.replaceChildren();
    dialog.classList.toggle('zoom',zoom);
    setText('modalTitle',t(zoom?'scan':'help'));
    if (zoom) {
      const qr = byId('qrcode').querySelector('canvas');
      if (!qr) return;
      const box = document.createElement('div');
      box.className = 'qrLarge';
      const enlarged = document.createElement('canvas');
      enlarged.width = qr.width;
      enlarged.height = qr.height;
      enlarged.getContext('2d').drawImage(qr,0,0);
      box.append(enlarged);
      const summary = document.createElement('p');
      summary.className='center';
      summary.textContent = chain + ' · ' + quantity;
      const address = document.createElement('div');
      address.className='address';
      address.textContent = byId('walletAddress').textContent;
      content.append(box,summary,address);
    } else {
      ['networkHelp','afterHelp','lateHelp'].forEach(key=>{
        const p = document.createElement('p'); p.textContent=t(key); content.append(p);
      });
    }
    dialog.showModal();
  }
  byId('help').onclick = () => openDialog(false);
  byId('zoom').onclick = () => openDialog(true);
  byId('closeDialog').onclick = () => dialog.close();
  dialog.addEventListener('click',e => {
    if(e.target!==dialog)return;
    const r=dialog.getBoundingClientRect();
    if(e.clientX<r.left||e.clientX>r.right||e.clientY<r.top||e.clientY>r.bottom)dialog.close();
  });
  byId('copyOrder').onclick = async () => {
    const value=byId('orderIdQ').textContent.trim();
    if(!value || value==='--')return;
    const toast=byId('cmusToast');
    let copied=false;
    try{await navigator.clipboard.writeText(value);copied=true;}catch{}
    toast.textContent=t(copied?'copied':'manual');
    toast.className='toast show';
    clearTimeout(toast._t);
    toast._t=setTimeout(()=>toast.classList.remove('show'),2400);
  };
  // Reload only the existing GET checkout URL. No extra order creation or notification.
  byId('query').onclick = byId('retryLoad').onclick = () => location.reload();
  new MutationObserver(localize).observe(root,{attributes:true,attributeFilter:['lang']});
  const values = new MutationObserver(details);
  ['payAmountQ','payNetworkQ','walletAddress'].forEach(id=>values.observe(byId(id),{childList:true,characterData:true,subtree:true}));
  new MutationObserver(events=>{
    if(events.some(m=>m.target===document.body || ['selectionStage','paymentStage','successModal','confirmingModal','canceledModal','timeoutModal'].includes(m.target.id)))syncOverlay();
  }).observe(document.body,{childList:true,subtree:true,attributes:true,attributeFilter:['style']});
  setTimeout(()=>{if(!byId('checkoutLoading').hidden){byId('retryLoad').hidden=false;setText('loadingText',t('slow'));}},6000);
  localize();
  syncOverlay();
})();