import type { IndexHtmlTransformContext, Plugin } from 'vite'

// Only suggest files. Vue Router still decides which component to execute, and
// the locale loader remains responsible for selecting and installing messages.
type Bundle = NonNullable<IndexHtmlTransformContext['bundle']>

function assetsFor(bundle: Bundle, suffix: string): string[] {
  // A dictionary shared with the admin loader can be a common chunk without a facade.
  const found = Object.values(bundle).find(item => item.type === 'chunk' &&
    [item.facadeModuleId, ...item.moduleIds].some(id => id?.replace(/\\/g, '/').endsWith(suffix)))
  if (!found || found.type !== 'chunk') return []
  const files = new Set<string>()
  function collect(name: string) {
    const item = bundle[name]
    if (!item || item.type !== 'chunk' || files.has(name)) return
    files.add(name)
    item.viteMetadata?.importedCss.forEach(file => files.add(file))
    item.imports.forEach(collect)
  }
  collect(found.fileName)
  return Array.from(files)
}

export function initialPreload(): Plugin {
  return {
    name: 'initial-route-preload',
    apply: 'build',
    transformIndexHtml: {
      order: 'post',
      handler(html, { bundle }) {
        if (!bundle) return html
        const common = new Set(assetsFor(bundle, '/index.html'))
        const entry = (suffix: string) => assetsFor(bundle, suffix)
          .filter(file => !common.has(file) && /^assets\/[\w.-]+\.(js|css)$/.test(file))
          .map(file => '/' + file)
        const files = {
          zh: entry('/src/i18n/locales/zh/base.ts'),
          en: entry('/src/i18n/locales/en/base.ts'),
          home: entry('/src/views/HomeView.vue'),
          login: entry('/src/views/auth/LoginView.vue'),
        }
        // The embedded web server replaces this placeholder with its per-request CSP nonce.
        // Avoid serving language-specific HTML from the shared index cache.
        if (Object.values(files).some(list => !list.length)) {
          throw new Error('Missing startup assets. Check route and locale entry names.')
        }
        const hints = `<script nonce="__CSP_NONCE_VALUE__">(function(a){
  var lang, p=location.pathname.replace(/\\/$/,'');
  try{lang=localStorage.getItem('sub2api_locale')}catch(e){}
  if(lang!=='en'&&lang!=='zh')lang=/^zh/i.test(navigator.language)?'zh':'en';
  var route=p===''||p==='/home'?a.home:p==='/login'?a.login:[];
  new Set(a[lang].concat(route)).forEach(function(url){
    var link=document.createElement('link'),css=url.endsWith('.css');
    link.rel=css?'preload':'modulepreload';
    if(css)link.as='style';
    link.crossOrigin='anonymous';
    link.href=url;
    document.head.appendChild(link);
  });
})(${JSON.stringify(files)});</script>`
        // Keep the charset declaration within the first 1024 bytes.
        return html.replace(/<meta charset=["']UTF-8["'][^>]*>/i, tag => tag + '\n    ' + hints)
      }
    }
  }
}
