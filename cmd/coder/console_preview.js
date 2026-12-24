'use strict';

// Static documents are a projection of task data. Never mount workspace
// nodes in the console. Use a positive list, an opaque sandbox without any
// permissions, and a second CSP that denies scripts, forms and network I/O.
const staticPreview = (() => {
  const html = new Set(('address article aside footer header h1 h2 h3 h4 h5 h6 main nav section blockquote div p span ' +
    'a br hr pre code b i em strong kbd mark small sub sup del ins s u q abbr time cite samp var bdi bdo wbr ' +
    'ol ul li dl dt dd figure figcaption picture img table caption colgroup col thead tbody tfoot tr th td ' +
    'details summary fieldset legend label button input select option textarea progress meter').split(' '));
  const svg = new Set(('svg g path rect line polyline polygon circle ellipse text tspan title desc defs ' +
    'linearGradient radialGradient stop clipPath mask marker').split(' '));
  const skip = new Set('script noscript iframe object embed template base meta audio video canvas math foreignObject'.split(' '));
  const attrs = new Set(('class id dir lang role title alt width height colspan rowspan span scope open hidden value placeholder ' +
    'checked selected type max min rows cols start reversed aria-label aria-hidden').split(' '));
  const svgAttrs = new Set(('viewBox preserveAspectRatio xmlns x y x1 x2 y1 y2 dx dy cx cy rx ry r d points fill fill-opacity fill-rule ' +
    'clip-path transform gradientTransform gradientUnits stroke stroke-width stroke-dasharray stroke-dashoffset stroke-linejoin ' +
    'stroke-linecap stroke-opacity text-anchor dominant-baseline opacity font-size font-weight font-family offset stop-color stop-opacity').split(' '));
  const standalone = new Set(['img', 'br', 'hr', 'wbr', 'input', 'col']);
  const raster = /\.(png|gif|jpe?g|webp)$/i;
  const escape = str => str.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');

  function imageType(path, bytes) {
    if (!raster.test(path) || !bytes) return '';
    const type = path.split('.').pop().toLowerCase().replace('jpg', 'jpeg');
    const signature = (...prefix) => prefix.every((x, i) => bytes[i] === x);
    if (type === 'png' && signature(137, 80, 78, 71, 13, 10, 26, 10)) return 'image/png';
    if (type === 'jpeg' && signature(255, 216, 255)) return 'image/jpeg';
    if (type === 'gif' && signature(71, 73, 70, 56) && [55, 57].includes(bytes[4]) && bytes[5] === 97) return 'image/gif';
    if (type === 'webp' && signature(82, 73, 70, 70) &&
        String.fromCharCode(...bytes.slice(8, 12)) === 'WEBP') return 'image/webp';
    return '';
  }

  function dataURL(type, blob) {
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.addEventListener('load', () => resolve(reader.result));
      reader.addEventListener('error', () => reject(reader.error));
      reader.readAsDataURL(blob.slice(0, blob.size, type));
    });
  }

  function relativeAsset(page, href, manifest) {
    // Only explicit, already listed siblings or descendants. An arbitrary
    // repository file must never be pulled into a preview by a document.
    if (!href || /[\\:\x00-\x1f]/.test(href) || href.startsWith('/')) return '';
    let parts;
    try { parts = decodeURIComponent(href.split(/[?#]/)[0]).split('/'); } catch (_) { return ''; }
    if (parts.some(p => !p || p === '..' || p.toLowerCase() === '.git' || /[\\:\x00-\x1f]/.test(p))) return '';
    const path = page.slice(0, page.lastIndexOf('/') + 1) + parts.filter(p => p !== '.').join('/');
    return manifest.has(path) ? path : '';
  }

  // Resource reads always use the same task and version as the selected
  // document. Limit their number and total bytes; unavailable or external
  // assets are omitted and never retried against another source.
  function resources(page, context) {
    const allowed = new Set(context.names);
    const cache = new Map();
    let remaining = 2 * 1024 * 1024;
    let omitted = 0;
    async function load(href, image) {
      const path = relativeAsset(page, href, allowed);
      if (!path || !(image ? raster : /\.css$/i).test(path)) return '';
      if (!cache.has(path)) {
        if (cache.size >= 12 || remaining <= 0) return '';
        cache.set(path, (async () => {
          try {
            const data = await filePreview.read(context.task, path, context.turn, context.signal);
            if (!data.blob || data.size > remaining) return '';
            remaining -= data.size;
            if (!image) return data.text || '';
            const type = imageType(path, data.bytes);
            return type ? await dataURL(type, data.blob) : '';
          } catch (err) {
            if (context.signal.aborted) throw err;
            return '';
          }
        })());
      }
      return cache.get(path);
    }
    return {
      async read(href, image) {
        const value = await load(href, image);
        if (!value) omitted++;
        return value;
      },
      omitted: () => omitted,
    };
  }

  async function documentSource(text, page, context, nonce) {
    const template = document.createElement('template');
    // Template contents belong to an inert document. They are only read
    // below and are never adopted into a browsing context.
    template.innerHTML = text;
    const assets = resources(page, context);
    let count = 0, embedded = 0;
    const styles = [];
    const inline = [];
    const tooComplex = () => new Error(t('This document is too complex for a static preview. View its source instead.'));

    async function project(node, depth) {
      if (++count > 6000 || depth > 64) throw tooComplex();
      if (node.nodeType === Node.TEXT_NODE) return escape(node.data);
      if (node.nodeType !== Node.ELEMENT_NODE) return '';
      const tag = node.localName;
      if (skip.has(tag) || (tag === 'title' && node.namespaceURI !== 'http://www.w3.org/2000/svg')) return '';
      if (tag === 'style') {
        styles.push(node.textContent);
        return '';
      }
      if (tag === 'link') {
        if (node.getAttribute('rel')?.toLowerCase() === 'stylesheet') {
          styles.push(await assets.read(node.getAttribute('href'), false));
        }
        return '';
      }
      const vector = node.namespaceURI === 'http://www.w3.org/2000/svg';
      const allowed = vector ? svg.has(tag) : html.has(tag);
      let start = '';
      if (allowed) {
        start = '<' + tag;
        for (const { name, value } of node.attributes) {
          if (name === 'style') {
            const id = inline.length;
            inline.push('[data-preview-id="' + id + '"]{' + value + '}');
            start += ' data-preview-id="' + id + '"';
          } else if (attrs.has(name) || (vector && svgAttrs.has(name))) {
            if (tag === 'input' && name === 'type' && !/^(text|radio|checkbox|number|button|date|range)$/i.test(value)) continue;
            start += ' ' + name + '="' + escape(value) + '"';
          }
        }
        if (['input', 'button', 'select', 'textarea'].includes(tag)) start += ' disabled';
        if (tag === 'img') {
          const src = node.getAttribute('src') || '';
          const url = /^data:image\/(?:png|gif|jpeg|webp);base64,[A-Za-z0-9+/]+=*$/i.test(src) ? src : await assets.read(src, true);
          embedded += url.length;
          if (embedded > 4 * 1024 * 1024) throw tooComplex();
          if (url) start += ' src="' + escape(url) + '"';
        }
        start += '>';
        if (standalone.has(tag)) return start;
      }
      const children = [];
      for (const child of node.childNodes) children.push(await project(child, depth + 1));
      return start + children.join('') + (allowed ? '</' + tag + '>' : '');
    }

    const body = [];
    for (const node of template.content.childNodes) body.push(await project(node, 0));
    const policy = "default-src 'none'; script-src 'none'; base-uri 'none'; form-action 'none'; " +
      "img-src data:; style-src 'nonce-" + nonce + "'; connect-src 'none'; frame-src 'none'";
    // Escape raw-text terminators even if they originated inside an
    // attribute or a local stylesheet. CSS only affects the child document.
    const css = [...styles, ...inline, '*,*::before,*::after{animation:none!important;transition:none!important}']
      .join('\n').replace(/<(?=\/|!)/g, '\\3c ');
    const srcdoc = '<!doctype html><html><head><meta charset="utf-8">' +
      '<meta http-equiv="Content-Security-Policy" content="' + policy + '">' +
      '<meta name="referrer" content="no-referrer">' +
      '<meta name="viewport" content="width=device-width,initial-scale=1">' +
      '<style nonce="' + nonce + '">' + css + '</style></head><body>' + body.join('') + '</body></html>';
    return { srcdoc, omitted: assets.omitted() };
  }


  function enlarge(path, content, trigger) {
    const dialog = el('dialog', 'visual-dialog');
    dialog.setAttribute('aria-label', t('Expanded preview of {file}', { file: path }));
    const bar = el('div', 'visual-toolbar');
    const copy = content.cloneNode(true);
    const close = el('button', 'secondary', t('Close'));
    close.type = 'button';
    close.autofocus = true;
    close.addEventListener('click', () => dialog.close());
    bar.append(el('strong', '', path));
    if (copy.classList.contains('preview-page')) {
      const width = el('button', 'ghost preview-width', t('Phone width'));
      width.type = 'button';
      width.setAttribute('aria-pressed', String(copy.classList.contains('preview-phone')));
      width.addEventListener('click', () => width.setAttribute('aria-pressed', String(copy.classList.toggle('preview-phone'))));
      bar.append(width);
    }
    bar.append(close);
    dialog.append(bar, copy);
    dialog.addEventListener('close', () => {
      dialog.remove();
      if (trigger.isConnected) trigger.focus();
    });
    // Scope it to this view so task changes also remove a modal preview.
    content.parentElement.append(dialog);
    dialog.showModal();
  }

  function showImage(container, path, data) {
    const type = imageType(path, data.bytes);
    if (!type) return false;
    const image = el('img', 'preview-image');
    image.alt = path;
    const description = el('p', 'preview-notice', t('loading…'));
    const frame = el('div', 'preview-image-area');
    const expand = el('button', 'secondary preview-expand', t('Expand preview'));
    expand.type = 'button';
    expand.disabled = true;
    expand.addEventListener('click', () => enlarge(path, frame, expand));
    const failed = () => {
      image.hidden = true;
      description.textContent = t('The image could not be decoded. Download to inspect the original file.');
    };
    image.addEventListener('error', failed);
    image.addEventListener('load', () => {
      expand.disabled = false;
      description.textContent = t('{width} × {height} pixels', { width: image.naturalWidth, height: image.naturalHeight });
    });
    frame.append(image);
    container.append(frame, description, expand);
    dataURL(type, data.blob).then(url => { if (image.isConnected) image.src = url; }, failed);
    return true;
  }

  function showDocument(container, path, data, context) {
    if (!/\.(?:html?|svg)$/i.test(path) || !data.text) return false;
    const nonce = document.querySelector('link[rel="stylesheet"]')?.nonce;
    if (!/^[a-f0-9]{32}$/.test(nonce)) return false;
    const modes = el('div', 'preview-modes');
    const page = el('div', 'preview-page');
    const source = el('pre', 'file-preview-text preview-source', data.text);
    const notice = el('p', 'preview-notice');
    const message = el('p', 'preview-notice', t('loading…'));
    const button = label => {
      const node = el('button', 'ghost', label);
      node.type = 'button';
      modes.append(node);
      return node;
    };
    const rendered = button(t('Static view'));
    const code = button(t('Source'));
    const compact = button(t('Phone width'));
    compact.classList.add('preview-width');
    const expand = button(t('Expand preview'));
    expand.classList.add('preview-expand');
    expand.disabled = true;
    expand.addEventListener('click', () => enlarge(path, page, expand));
    const toggle = showPage => {
      source.hidden = showPage;
      page.hidden = !showPage;
      notice.hidden = !showPage;
      compact.hidden = !showPage;
      expand.hidden = !showPage;
      rendered.setAttribute('aria-pressed', String(showPage));
      code.setAttribute('aria-pressed', String(!showPage));
    };
    rendered.addEventListener('click', () => toggle(true));
    code.addEventListener('click', () => toggle(false));
    compact.setAttribute('aria-pressed', 'false');
    compact.addEventListener('click', () => {
      compact.setAttribute('aria-pressed', String(page.classList.toggle('preview-phone')));
    });
    toggle(true);
    page.append(message);
    container.append(modes, notice, page, source);
    notice.textContent = t('Static preview. Scripts, links, forms and external resources are disabled.');
    documentSource(data.text, path, context, nonce).then(({ srcdoc, omitted }) => {
      if (!page.isConnected || context.signal.aborted) return;
      const frame = el('iframe', 'preview-frame');
      frame.title = t('Static preview of {file}', { file: path });
      frame.setAttribute('sandbox', '');
      frame.setAttribute('referrerpolicy', 'no-referrer');
      frame.srcdoc = srcdoc;
      page.replaceChildren(frame);
      expand.disabled = false;
      if (omitted) notice.textContent += ' ' + t('{count} resources omitted.', { count: omitted });
    }).catch(err => {
      if (!context.signal.aborted) message.textContent = t('Preview unavailable: {error}', { error: err.message });
    });
    return true;
  }

  return { showDocument, showImage, relativeAsset, imageType, raster };
})();
