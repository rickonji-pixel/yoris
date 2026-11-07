'use strict';

// 只用 DOM 文本节点生成常用 Markdown，不解释原始 HTML，也不加载外部脚本。
(() => {
  function inline(parent, text) {
    const pattern = /(\*\*([^*]+)\*\*|`([^`]+)`|\[([^\]]+)\]\(([^\s)]+)\))/g;
    let cursor = 0;
    for (const m of text.matchAll(pattern)) {
      parent.append(document.createTextNode(text.slice(cursor, m.index)));
      let node;
      if (m[2]) { node = document.createElement('strong'); node.textContent = m[2]; }
      else if (m[3]) { node = document.createElement('code'); node.textContent = m[3]; }
      else {
        let url;
        try { url = new URL(m[5]); } catch (_) { /* Invalid links remain text. */ }
        if (url && ['https:', 'http:'].includes(url.protocol)) {
          node = document.createElement('a'); node.href = url.href;
          node.target = '_blank'; node.rel = 'noopener noreferrer'; node.textContent = m[4];
        } else { node = document.createTextNode(m[4]); }
      }
      parent.append(node); cursor = m.index + m[0].length;
    }
    parent.append(document.createTextNode(text.slice(cursor)));
  }
  function cells(line) { return line.trim().replace(/^\|/, '').replace(/\|$/, '').split('|').map(s => s.trim()); }
  function renderMarkdown(target, value) {
    target.replaceChildren();
    target.classList.add('formatted');
    const lines = value.replace(/\r\n/g, '\n').split('\n');
    let i = 0;
    while (i < lines.length) {
      const line = lines[i];
      if (!line.trim()) { i++; continue; }
      if (/^\s*```/.test(line)) {
        const code = document.createElement('code'); const pre = document.createElement('pre'); const body = [];
        i++; while (i < lines.length && !/^\s*```/.test(lines[i])) body.push(lines[i++]);
        if (i < lines.length) i++;
        code.textContent = body.join('\n'); pre.append(code); target.append(pre); continue;
      }
      const heading = /^(#{1,4})\s+(.+)$/.exec(line);
      if (heading) { const node = document.createElement('h' + heading[1].length); inline(node, heading[2]); target.append(node); i++; continue; }
      if (line.includes('|') && i + 1 < lines.length && cells(lines[i+1]).every(s => /^:?-{3,}:?$/.test(s))) {
        const wrap = document.createElement('div'); wrap.className = 'table-scroll';
        const table = document.createElement('table'); const head = document.createElement('thead'); const body = document.createElement('tbody');
        function row(text, kind, parent) { const tr = document.createElement('tr'); for (const cell of cells(text)) { const td = document.createElement(kind); inline(td, cell); tr.append(td); } parent.append(tr); }
        row(line, 'th', head); i += 2;
        while (i < lines.length && lines[i].includes('|') && lines[i].trim()) row(lines[i++], 'td', body);
        table.append(head, body); wrap.append(table); target.append(wrap); continue;
      }
      const bullet = /^\s*(?:[-*+]\s+|\d+\.\s+)/;
      if (bullet.test(line)) {
        const ordered = /^\s*\d+\./.test(line); const list = document.createElement(ordered ? 'ol' : 'ul');
        while (i < lines.length && bullet.test(lines[i]) && /^\s*\d+\./.test(lines[i]) === ordered) {
          const item = document.createElement('li'); inline(item, lines[i++].replace(bullet, '')); list.append(item);
        }
        target.append(list); continue;
      }
      if (/^>\s?/.test(line)) { const quote = document.createElement('blockquote'); inline(quote, line.replace(/^>\s?/, '')); target.append(quote); i++; continue; }
      const paragraph = document.createElement('p'); const body = [line]; i++;
      while (i < lines.length && lines[i].trim() && !/^(?:#{1,4}\s|\s*```|>\s?|\s*[-*+]\s|\s*\d+\.\s)/.test(lines[i])) {
        if (lines[i].includes('|') && i+1 < lines.length && cells(lines[i+1]).every(s => /^:?-{3,}:?$/.test(s))) break;
        body.push(lines[i++]);
      }
      inline(paragraph, body.join('\n')); target.append(paragraph);
    }
  }
  globalThis.HarnessRender = { renderMarkdown };
})();
