'use strict';

// 运行真实渲染函数，用最小 DOM 替身验证消息归并和 Markdown 安全边界。
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const source = fs.readFileSync(path.join(__dirname, '../internal/webapp/static/app.js'), 'utf8');
const markdown = fs.readFileSync(path.join(__dirname, '../internal/webapp/static/chat-render.js'), 'utf8');
const start = source.indexOf('  function renderEvent(event, run) {');
const end = source.indexOf('  function metaRow(', start);
assert.ok(start >= 0 && end > start);

const wire = fs.readFileSync(path.join(__dirname,'../internal/webapp/static/wire-json.js'),'utf8');
const codec = vm.runInNewContext(wire+';WireJSON');
const rawArgs = '{"order":9007199254740993,"amounts":[1.00000000000000001],"name":"ordinary 1.0001"}';
const args = codec.parse(rawArgs);
assert.equal(JSON.stringify(args),rawArgs);
assert.equal(codec.display(args.order),'9007199254740993');
assert.equal(JSON.stringify(codec.number('09007199254740993')),'9007199254740993');
assert.equal(JSON.stringify(codec.number('-.5')),'-0.5');

function fixture() {
  class Node {
    constructor(tag, className = '', text = '') {
      this.tag = tag; this.className = className; this.children = []; this.text = String(text); this.hidden = false;
      this.dataset = {};
      this.classList = { add: name => { this.className += ' ' + name; } };
    }
    get textContent() { return this.text + this.children.map(n => n.textContent).join(''); }
    set textContent(value) { this.text = String(value); this.children = []; }
    append(...nodes) { this.children.push(...nodes); }
    prepend(...nodes) { this.children.unshift(...nodes); }
    replaceChildren(...nodes) { this.text = ''; this.children = nodes; }
  }
  const element = (tag, className, text) => new Node(tag, className, text);
  const nodes = Object.fromEntries(['timeline', 'timeline-empty', 'activity', 'activity-text', 'header-usage'].map(id => [id, element('div')]));
  const context = {
    element, $: id => nodes[id], URL, scopeQuery: () => 'project_id=demo',
    document: { createElement: tag => element(tag), createTextNode: text => element('#text', '', text) },
    actionName: name => name, readable: value => JSON.stringify(value), errorText: error => error.message
  };
  vm.createContext(context);
  vm.runInContext(markdown, context);
  vm.runInContext(source.slice(start, end), context);
  vm.runInContext(source.slice(source.indexOf('  function showSteering('),source.indexOf('  function renderTranscript()')), context);
  const run = { eventCount: 0, modelRequests: 0, messageNodes: new Map(), toolNodes: new Map() };
  return { run, nodes, element, showSteering:context.showSteering, markdown: context.HarnessRender.renderMarkdown, render: event => context.renderEvent(event, run) };
}

const events = [
  { type: 'assistant_delta', message_id: 'step-1-assistant', message: '第一段' },
  { type: 'assistant_delta', message_id: 'step-1-assistant', message: '第二段' },
  { type: 'assistant', message_id: 'step-1-assistant', message: '第一段第二段' },
  { type: 'assistant_delta', message_id: 'step-2-assistant', message: '最终答复' },
  { type: 'final', message_id: 'step-2-assistant', message: '最终答复' }
];
const live = fixture();
const guidance = live.element('div');
const repeatedText = {messages:[{id:'a',text:'补充要求'},{id:'b',text:'补充要求'}]};
live.showSteering(guidance,'task-1',repeatedText);
live.showSteering(guidance,'task-1',repeatedText);
assert.equal(guidance.textContent,'任务补充补充要求补充要求');
assert.deepEqual(guidance.children[1].children.map(n=>n.dataset.steerId),['a','b']);
live.showSteering(guidance,'task-2',{messages:[]});
assert.ok(guidance.hidden);
assert.ok(!guidance.textContent.includes('补充要求'));
live.render({type:'model_request'});
assert.equal(live.nodes.activity.hidden, false);
live.render(events[0]);
assert.equal(live.run.messageNodes.get('step-1-assistant').body.textContent, '第一段');
assert.equal(live.run.messageNodes.get('step-1-assistant').heading.textContent, '生成中');
assert.equal(live.nodes.activity.hidden, true);
for (const event of events.slice(1)) live.render(event);
assert.equal(live.nodes.timeline.children.length, 2);
assert.equal(live.run.messageNodes.get('step-1-assistant').body.textContent, '第一段第二段');
// 终态校准全文，不能把全文重复追加到增量文字后。
live.render(events.at(-1));
assert.equal(live.run.messageNodes.get('step-2-assistant').body.textContent, '最终答复');
const replay = fixture();
for (const event of events) replay.render(event);
for (const id of live.run.messageNodes.keys()) assert.equal(replay.run.messageNodes.get(id).body.textContent, live.run.messageNodes.get(id).body.textContent);
const interrupted = fixture();
interrupted.render(events[0]);
interrupted.render({ type: 'assistant_incomplete', message_id: 'step-1-assistant' });
assert.equal(interrupted.run.messageNodes.get('step-1-assistant').body.textContent, '第一段');
assert.equal(interrupted.run.messageNodes.get('step-1-assistant').heading.textContent, '已中断 · 内容未完成');

// Worker 接管会从本步重新生成，旧所有者的半截正文和新答复必须区分。
const takeover = fixture();
takeover.render({type:'assistant_delta', message_id:'1/step-2-assistant', message:'旧的半截'});
takeover.render({type:'worker_resumed'});
takeover.render({type:'assistant_delta', message_id:'2/step-2-assistant', message:'新的结果'});
assert.equal(takeover.run.messageNodes.get('1/step-2-assistant').heading.textContent, '已中断 · 任务已恢复');
assert.equal(takeover.run.messageNodes.get('2/step-2-assistant').body.textContent, '新的结果');

// 同一工具的不同调用分别展示，同一调用的各阶段合为一张卡。
const tool = fixture();
tool.render({type:'tool_start', tool:'reports__save', call_id:'c1', arguments:{filename:'a.md'}});
tool.render({type:'approval_required', tool:'reports__save', call_id:'c1'});
assert.equal(tool.run.toolNodes.get('0:c1').status.textContent, '等待确认');
tool.render({type:'tool_result', tool:'reports__save', response:{call_id:'c1', ok:false, error:{code:'USER_DENIED', message:'denied'}}});
assert.equal(tool.run.toolNodes.get('0:c1').status.textContent, '已拒绝');
assert.equal(tool.nodes.timeline.children.length, 1);
tool.render({type:'tool_start', tool:'reports__save', call_id:'c2'});
assert.equal(tool.nodes.timeline.children.length, 2);
tool.render({type:'tool_start', step_id:2, tool:'reports__save', call_id:'c1', arguments:{filename:'b.md'}});
assert.equal(tool.nodes.timeline.children.length, 3);
assert.equal(tool.run.toolNodes.get('0:c1').status.textContent, '已拒绝');
assert.ok(tool.run.toolNodes.get('2:c1').arguments.textContent.includes('b.md'));
assert.ok(tool.run.toolNodes.get('2:c1').preview.textContent.includes('b.md'));

// Layer 1 折叠与 token 遥测展示。
tool.render({type:'model_usage', message:'input=12400 output=320; input estimate=12000'});
assert.equal(tool.nodes['header-usage'].textContent, '12.4K tokens');
tool.render({type:'context_pruned', message:'已程序性折叠较早 6 组工具输出'});
assert.equal(tool.nodes['header-usage'].textContent, '12.4K tokens · 折叠 1');
assert.ok(tool.nodes.timeline.children.at(-1).textContent.includes('已程序性折叠较早 6 组工具输出'));

// 模型文本只能生成文本节点及允许的格式；原始 HTML 和危险链接不得执行。
const target = live.element('div');
live.markdown(target, '# 标题\n\n**重点** [文档](https://example.com) [危险](javascript:evil)\n\n<img src=x onerror=evil>\n\n| 名称 | 值 |\n| --- | --- |\n| A | 1 |\n\n```go\nfmt.Println("hi")\n```');
function descendants(node) { return [node, ...node.children.flatMap(descendants)]; }
const all = descendants(target);
assert.equal(all.filter(n => n.tag === 'a').length, 1);
assert.equal(all.find(n => n.tag === 'a').href, 'https://example.com/');
assert.equal(all.find(n => n.tag === 'a').rel, 'noopener noreferrer');
assert.ok(target.textContent.includes('<img src=x onerror=evil>'));
assert.ok(!all.some(n => n.tag === 'img' || n.tag === 'script'));
assert.ok(['h1','strong','table','code'].every(tag => all.some(n => n.tag === tag)));
console.log('PASS: incremental rendering, final reconciliation, replay, interruption, tool cards, safe Markdown.');
