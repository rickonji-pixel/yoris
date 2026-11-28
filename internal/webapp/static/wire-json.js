// Tool arguments may contain identifiers and decimal amounts beyond JavaScript's precision.
globalThis.WireJSON = (() => {
  const isRaw = value => typeof JSON.isRawJSON === 'function' && JSON.isRawJSON(value);

  function parse(text) {
    if (typeof JSON.rawJSON === 'function') {
      return JSON.parse(text, (_key, value, context) => {
        if (typeof value === 'number' && context?.source && String(value) !== context.source) {
          return JSON.rawJSON(context.source);
        }
        return value;
      });
    }
    // Older browsers can handle ordinary payloads. Refuse to silently change a numeric literal.
    const tokens = text.match(/"(?:\\.|[^"\\])*"|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g) || [];
    if (tokens.some(t => t[0] !== '"' && String(Number(t)) !== t)) {
      throw new Error('当前浏览器无法原样处理这些数字，请使用新版浏览器。');
    }
    return JSON.parse(text);
  }

  function number(raw) {
    // Numeric input fields also accept .5 and leading zeroes; normalize those spellings before parsing.
    const text = raw.trim().replace(/^\+/, '')
      .replace(/^(-?)\./, (_, sign) => sign + '0.')
      .replace(/^(-?)0+(?=\d)/, '$1')
      .replace(/\.(?=$|[eE])/, '.0');
    if (!/^-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?$/.test(text)) throw new Error('请输入有效数字。');
    return parse(text);
  }
  const display = value => isRaw(value) ? value.rawJSON : String(value);
  return {parse, number, display, isRaw};
})();
