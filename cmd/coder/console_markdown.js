'use strict';

// Dependency-free Markdown subset renderer for the console. The parser returns
// a plain AST rather than HTML so untrusted model output can always be mounted
// through textContent-backed DOM nodes; this file deliberately never performs
// HTML escaping because it never creates HTML strings.
(function exposeMarkdown(root, factory) {
  if (typeof module === 'object' && module.exports) module.exports = factory();
  else root.coderMarkdown = factory();
})(typeof globalThis !== 'undefined' ? globalThis : window, function markdownModule() {
  const MAX_INLINE_DEPTH = 20;
  const MAX_BLOCKQUOTE_DEPTH = 8;

  function mergeText(nodes, text) {
    if (!text) return;
    const last = nodes[nodes.length - 1];
    if (last && last.type === 'text') last.text += text;
    else nodes.push({ type: 'text', text });
  }

  function isMarkdownPunctuation(char) {
    return '\\`*_{}[]()#+-.!>|~'.includes(char);
  }

  function safeLinkHref(raw) {
    const href = String(raw || '').trim();
    if (!href || /[\u0000-\u0020]/.test(href)) return '';
    try {
      const parsed = new URL(href);
      if (parsed.protocol === 'https:' || parsed.protocol === 'http:' || parsed.protocol === 'mailto:') return parsed.href;
    } catch (_) {
      // Invalid or relative URLs are rendered as ordinary text. Transcript
      // links are convenience navigation, not executable workflow evidence.
    }
    return '';
  }

  function findClosing(text, marker, start) {
    const end = text.indexOf(marker, start);
    return end >= start ? end : -1;
  }

  function consumeBareURL(text, start) {
    const rest = text.slice(start);
    if (!rest.startsWith('http://') && !rest.startsWith('https://')) return null;
    const before = start === 0 ? '' : text[start - 1];
    if (before && !/[\s(\[{<]/.test(before)) return null;
    const match = rest.match(/^https?:\/\/[^\s<>\[\]()]+/);
    if (!match) return null;
    let raw = match[0];
    // Sentence punctuation normally belongs to the surrounding prose rather
    // than the URL. This conservative trim avoids surprising users while still
    // preserving meaningful path characters inside the URL.
    let trailing = '';
    while (/[.,;:!?]$/.test(raw)) {
      trailing = raw.slice(-1) + trailing;
      raw = raw.slice(0, -1);
    }
    return { raw, trailing, end: start + raw.length };
  }

  function linkDestinationEnd(text, start) {
    // Coding-agent links often point at documentation or wiki URLs whose paths
    // contain balanced parentheses. A naive indexOf(')') truncates those URLs;
    // scan the delimiter instead while honoring backslash escapes. This is a
    // deliberately small subset of CommonMark, not a general inline parser.
    let depth = 0;
    for (let index = start; index < text.length; index++) {
      const char = text[index];
      if (char === '\\') {
        index++;
        continue;
      }
      if (char === '(') {
        depth++;
        continue;
      }
      if (char === ')') {
        if (depth === 0) return index;
        depth--;
      }
    }
    return -1;
  }

  // parseInline recognizes a deliberately small chat-oriented subset: escaped
  // punctuation, inline code, asterisk strong/emphasis spans, explicit Markdown
  // links, and bare http(s) URLs. Underscore emphasis is intentionally outside
  // the subset because coding transcripts use snake_case and __dunder__ far
  // more often than that formatting form; unsupported constructs remain visible
  // as literal text rather than rewriting copyable identifiers.
  function parseInline(text, depth) {
    if (depth === undefined) depth = 0;
    const nodes = [];
    if (!text || depth > MAX_INLINE_DEPTH) {
      mergeText(nodes, text || '');
      return nodes;
    }
    let buffer = '';
    let index = 0;
    const flush = () => {
      mergeText(nodes, buffer);
      buffer = '';
    };
    while (index < text.length) {
      const char = text[index];
      if (char === '\\' && index + 1 < text.length && isMarkdownPunctuation(text[index + 1])) {
        buffer += text[index + 1];
        index += 2;
        continue;
      }
      if (char === '\n') {
        flush();
        nodes.push({ type: 'linebreak' });
        index++;
        continue;
      }
      const bare = consumeBareURL(text, index);
      if (bare) {
        flush();
        nodes.push({ type: 'link', href: bare.raw, children: [{ type: 'text', text: bare.raw }] });
        index = bare.end;
        continue;
      }
      if (char === '`') {
        let tickCount = 1;
        while (text[index + tickCount] === '`') tickCount++;
        const marker = '`'.repeat(tickCount);
        const end = text.indexOf(marker, index + tickCount);
        if (end !== -1) {
          flush();
          nodes.push({ type: 'code', text: text.slice(index + tickCount, end) });
          index = end + tickCount;
          continue;
        }
      }
      if (text.startsWith('**', index) && depth < MAX_INLINE_DEPTH) {
        const end = findClosing(text, '**', index + 2);
        if (end > index + 2) {
          flush();
          nodes.push({ type: 'strong', children: parseInline(text.slice(index + 2, end), depth + 1) });
          index = end + 2;
          continue;
        }
      }
      if (char === '*' && depth < MAX_INLINE_DEPTH) {
        const end = findClosing(text, char, index + 1);
        if (end > index + 1 && !/\s/.test(text[index + 1])) {
          flush();
          nodes.push({ type: 'emphasis', children: parseInline(text.slice(index + 1, end), depth + 1) });
          index = end + 1;
          continue;
        }
      }
      if (char === '[' && depth < MAX_INLINE_DEPTH) {
        const labelEnd = text.indexOf('](', index + 1);
        if (labelEnd > index + 1) {
          const hrefEnd = linkDestinationEnd(text, labelEnd + 2);
          if (hrefEnd > labelEnd + 2) {
            const href = safeLinkHref(text.slice(labelEnd + 2, hrefEnd));
            if (href) {
              flush();
              nodes.push({ type: 'link', href, children: parseInline(text.slice(index + 1, labelEnd), depth + 1) });
              index = hrefEnd + 1;
              continue;
            }
          }
        }
      }
      buffer += char;
      index++;
    }
    flush();
    return nodes;
  }

  function fenceStart(line) {
    const match = line.match(/^\s{0,3}(`{3,}|~{3,})\s*([A-Za-z0-9_+.-]+)?\s*$/);
    if (!match) return null;
    return { marker: match[1], language: match[2] || '' };
  }

  function fenceEnd(line, opener) {
    const trimmed = line.trim();
    if (!trimmed.startsWith(opener.marker[0])) return false;
    return trimmed.length >= opener.marker.length && new RegExp('^' + (opener.marker[0] === '`' ? '`' : '~') + '+\\s*$').test(trimmed);
  }

  function headingStart(line) {
    const match = line.match(/^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$/);
    if (!match) return null;
    return { depth: match[1].length, text: match[2] };
  }

  function listItemStart(line) {
    const unordered = line.match(/^\s{0,3}([-*+])\s+(.+)$/);
    if (unordered) return { ordered: false, text: unordered[2] };
    const ordered = line.match(/^\s{0,3}(\d{1,9})[.)]\s+(.+)$/);
    if (ordered) return { ordered: true, text: ordered[2] };
    return null;
  }

  function quoteStart(line) {
    return /^\s{0,3}> ?/.test(line);
  }

  // A thematic break in the chat-oriented subset: three or more of the same
  // marker character, optionally separated by spaces. Kept deliberately
  // narrower than CommonMark (no mixed markers) because transcripts use ---
  // far more often than exotic forms, and a too-eager rule would eat ordinary
  // punctuation.
  function hrStart(line) {
    return /^\s{0,3}(\*\s*){3,}$/.test(line) || /^\s{0,3}(-\s*){3,}$/.test(line) || /^\s{0,3}(_\s*){3,}$/.test(line);
  }

  // splitTableRow breaks one pipe-table row into cells. Outer pipes are
  // optional per GFM; backslash-escaped pipes stay literal inside a cell.
  function splitTableRow(line) {
    const cells = [];
    let buffer = '';
    let escaped = false;
    for (const char of line.trim()) {
      if (escaped) {
        buffer += char === '|' ? '|' : '\\' + char;
        escaped = false;
        continue;
      }
      if (char === '\\') {
        escaped = true;
        continue;
      }
      if (char === '|') {
        cells.push(buffer);
        buffer = '';
        continue;
      }
      buffer += char;
    }
    if (escaped) buffer += '\\';
    cells.push(buffer);
    // Outer pipes produce empty first/last cells that are not real columns.
    if (cells.length && cells[0].trim() === '') cells.shift();
    if (cells.length && cells[cells.length - 1].trim() === '') cells.pop();
    return cells.map((cell) => cell.trim());
  }

  // tableDelimiter parses the | --- | :-: | ---: | row: every cell must be
  // only dashes with optional leading/trailing alignment colons, or the line
  // is not a delimiter and the pipe text above it stays an ordinary paragraph.
  function tableDelimiter(line) {
    if (line.indexOf('|') === -1) return null;
    const cells = splitTableRow(line);
    if (!cells.length) return null;
    const aligns = [];
    for (const cell of cells) {
      const match = cell.match(/^(:?)-{1,}(:?)$/);
      if (!match) return null;
      aligns.push(match[1] === ':' && match[2] === ':' ? 'center' : match[1] === ':' ? 'left' : match[2] === ':' ? 'right' : '');
    }
    return aligns;
  }

  // A pipe table is a header row containing at least one pipe immediately
  // followed by a delimiter row with the same column count tolerance GFM
  // applies loosely; ragged body rows are padded/truncated to the header.
  function tableStart(lines, index) {
    if (index + 1 >= lines.length) return null;
    const headerLine = lines[index];
    if (headerLine.indexOf('|') === -1 || !headerLine.trim()) return null;
    const aligns = tableDelimiter(lines[index + 1]);
    if (!aligns) return null;
    const header = splitTableRow(headerLine);
    if (!header.length) return null;
    return { header, aligns, columns: Math.max(header.length, aligns.length) };
  }

  function blockStart(line) {
    return !!(fenceStart(line) || headingStart(line) || listItemStart(line) || quoteStart(line) || hrStart(line));
  }

  // parseMarkdown supports the block structures most coding agents actually
  // emit in chat: fenced code, headings, simple ordered/unordered lists,
  // blockquotes, pipe tables, thematic breaks and paragraphs. Indented code
  // intentionally remains a literal paragraph rather than being half-parsed
  // into misleading UI.
  function parseMarkdown(source, quoteDepth) {
    if (quoteDepth === undefined) quoteDepth = 0;
    const text = String(source === undefined || source === null ? '' : source).replace(/\r\n?/g, '\n');
    const lines = text.split('\n');
    const blocks = [];
    let index = 0;
    while (index < lines.length) {
      const line = lines[index];
      if (!line.trim()) {
        index++;
        continue;
      }
      const fence = fenceStart(line);
      if (fence) {
        const codeLines = [];
        index++;
        while (index < lines.length && !fenceEnd(lines[index], fence)) {
          codeLines.push(lines[index]);
          index++;
        }
        if (index < lines.length) index++;
        blocks.push({ type: 'code', language: fence.language, text: codeLines.join('\n') });
        continue;
      }
      const table = tableStart(lines, index);
      if (table) {
        index += 2;
        const rows = [];
        while (index < lines.length && lines[index].indexOf('|') !== -1 && lines[index].trim()) {
          rows.push(splitTableRow(lines[index]));
          index++;
        }
        blocks.push({ type: 'table', header: table.header, aligns: table.aligns, columns: table.columns, rows });
        continue;
      }
      if (hrStart(line)) {
        blocks.push({ type: 'hr' });
        index++;
        continue;
      }
      const heading = headingStart(line);
      if (heading) {
        blocks.push({ type: 'heading', depth: heading.depth, children: parseInline(heading.text) });
        index++;
        continue;
      }
      if (quoteStart(line) && quoteDepth < MAX_BLOCKQUOTE_DEPTH) {
        const quoteLines = [];
        while (index < lines.length && quoteStart(lines[index])) {
          quoteLines.push(lines[index].replace(/^\s{0,3}> ?/, ''));
          index++;
        }
        blocks.push({ type: 'quote', children: parseMarkdown(quoteLines.join('\n'), quoteDepth + 1) });
        continue;
      }
      const item = listItemStart(line);
      if (item) {
        const ordered = item.ordered;
        const items = [];
        while (index < lines.length) {
          const current = listItemStart(lines[index]);
          if (!current || current.ordered !== ordered) break;
          const itemLines = [current.text];
          index++;
          // A two-space continuation is part of the same chat list item. This
          // intentionally stays simple: nested list semantics are preserved as
          // literal continuation text rather than reparsed into fake hierarchy.
          while (index < lines.length && /^\s{2,}\S/.test(lines[index]) && !listItemStart(lines[index])) {
            itemLines.push(lines[index].replace(/^\s{1,4}/, ''));
            index++;
          }
          items.push({ children: parseInline(itemLines.join('\n')) });
        }
        blocks.push({ type: 'list', ordered, items });
        continue;
      }
      const paragraphLines = [line];
      index++;
      while (index < lines.length && lines[index].trim() && !blockStart(lines[index])) {
        paragraphLines.push(lines[index]);
        index++;
      }
      blocks.push({ type: 'paragraph', children: parseInline(paragraphLines.join('\n')) });
    }
    return blocks;
  }

  return {
    parseInline,
    parseMarkdown,
    safeLinkHref,
  };
});
