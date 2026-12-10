'use strict';
// Real browser: switching tasks must not send approval/cancellation to the wrong task.
const assert = require('node:assert/strict'), fs = require('node:fs'), path = require('node:path');
const {spawn, execFileSync} = require('node:child_process');
const {chromium} = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const root = path.resolve(__dirname, '..'), work = fs.mkdtempSync(path.join(root, '.work', 'concurrency-ui-'));
const binary = path.join(root, 'outputs/harness');
const config = path.join(work, 'test-service.json'); fs.writeFileSync(config, '{}');
const env = {PATH: process.env.PATH, LANG: 'en_US.UTF-8', TMPDIR: work, HARNESS_CONFIG: config};
const common = ['--workspace', work, '--home', path.join(work, 'state')];
let server, browser;
(async () => {
  execFileSync(binary, [...common, 'install', path.join(root, 'plugins/reports'), '--trust'], {env, stdio: 'ignore'});
  execFileSync(binary, [...common, 'enable', 'reports'], {env, stdio: 'ignore'});
  execFileSync(binary, [...common, 'tasks'], {env, stdio: 'ignore'});
  execFileSync('python3', ['-c', `
import sqlite3,json,sys
c=sqlite3.connect(sys.argv[1])
c.execute("INSERT INTO sessions(id,title,created_at) VALUES('saved-session','恢复测试','2026-11-08')")
c.execute("INSERT INTO tasks(id,session_id,goal,status,pause_reason,updated_at) VALUES('saved-task','saved-session','合成恢复任务','paused','recovery_required','2026-11-08')")
c.execute("INSERT INTO control_requests(id,task_id,kind,binding,step_no,payload,created_at) VALUES('saved-choice','saved-task','recovery','frozen',2,?,'2026-11-08')", (json.dumps({'tool':'external__notify','arguments':{'text':'synthetic notice','order_id':9007199254740993},'reason':'发送结果无法确认','warning':'重试可能重复发送'}),))
c.commit()
`, path.join(work, 'state/runtime.sqlite')], {env});
  server = spawn(binary, [...common, 'serve', '--addr', '127.0.0.1:0'], {env, stdio: ['ignore', 'ignore', 'pipe']});
  const url = await new Promise((resolve, reject) => {
    let output = ''; const timer = setTimeout(() => reject(Error('startup timeout')), 10000);
    server.stderr.on('data', data => { output += data; const m = output.match(/Local web: (http:\/\/[^\s]+)/); if (m) { clearTimeout(timer); resolve(m[1]); } });
    server.once('exit', () => { clearTimeout(timer); reject(Error('early exit')); });
  });
  browser = await chromium.launch({executablePath: process.env.CHROME_PATH || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome', headless: true});
  const page = await browser.newPage(); const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto(url);
  await page.waitForFunction(() => document.querySelector('#connection').textContent.includes('已连接'));
  const ids = await page.evaluate(async () => {
    const {token} = await (await fetch('/api/bootstrap')).json();
    const ids = [];
    for (const filename of ['a.md', 'b.md']) {
      const r = await fetch('/api/runs', {method: 'POST', headers: {'Content-Type': 'application/json', 'X-Harness-Token': token},
        body: JSON.stringify({mode: 'tool', plugin_id: 'reports', tool: 'save', arguments: {filename, content: filename}})});
      if (r.status !== 202) throw Error(await r.text()); ids.push((await r.json()).id);
    }
    return ids;
  });
  const select = id => page.locator(`.task-link[data-id="${id}"]`);
  await select(ids[0]).waitFor(); await select(ids[0]).click();
  await page.locator('#approval').waitFor({state: 'visible'});
  assert.match(await page.locator('#approval').innerText(), /a.md/);
  assert.equal(await page.locator('#new-task').isEnabled(), true);
  await select(ids[1]).click();
  await page.locator('#approval').waitFor({state: 'visible'});
  assert.match(await page.locator('#approval').innerText(), /b.md/);
  await select(ids[0]).click();
  await page.locator('#approval').waitFor({state: 'visible'});
  await page.locator('#cancel').click();
  await page.waitForFunction(() => document.querySelector('#run-status').textContent === '已停止');
  await select(ids[1]).click();
  await page.locator('#approval').waitFor({state: 'visible'});
  await page.locator('#approve').click();
  await page.waitForFunction(() => document.querySelector('#run-status').textContent === '已完成');
  assert.equal(fs.existsSync(path.join(work, 'outputs/reports/a.md')), false);
  assert.equal(fs.readFileSync(path.join(work, 'outputs/reports/b.md'), 'utf8'), 'b.md');
  await page.locator('#tasks-drawer > summary').click();
  await page.locator('#refresh-saved').click();
  const saved = page.locator('[data-task-id="saved-task"]');
  await saved.waitFor();
  assert.match(await saved.innerText(), /synthetic notice/);
  assert.match(await saved.innerText(), /9007199254740993/);
  assert.equal(await saved.getByRole('button', {name:'继续任务', exact:true}).isDisabled(), true);
  await saved.getByRole('button', {name:'跳过（结果仍未知）', exact:true}).click();
  await page.waitForFunction(() => {
    const card=document.querySelector('[data-task-id="saved-task"]');
    return card && [...card.querySelectorAll('button')].some(b=>b.textContent==='继续任务'&&!b.disabled);
  });
  const savedDecision=execFileSync('python3',['-c', "import sqlite3,sys;print(sqlite3.connect(sys.argv[1]).execute(\"SELECT decision FROM control_requests WHERE id='saved-choice'\").fetchone()[0])",path.join(work,'state/runtime.sqlite')],{env,encoding:'utf8'}).trim();
  assert.equal(savedDecision,'skip');
  assert.deepEqual(errors, []);
  console.log('PASS: real Chrome concurrent task list, switching pending approvals, new-task enabled, cancel A / approve B, saved recovery choice committed to SQLite, no JS errors.');
})().catch(error => { console.error(error); process.exitCode = 1; }).finally(async () => {
  if (browser) await browser.close();
  if (server && server.exitCode === null) { server.kill('SIGTERM'); await new Promise(resolve => server.once('exit', resolve)); }
  fs.rmSync(work, {recursive: true, force: true});
});
