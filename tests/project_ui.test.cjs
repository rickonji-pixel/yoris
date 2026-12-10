// Real browser through the ordinary composer, with a deterministic loopback model.
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs'), http = require('node:http'), path = require('node:path');
const {spawn} = require('node:child_process');
const {chromium} = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const root = path.resolve(__dirname, '..');
const work = fs.mkdtempSync(path.join(root,'.work','project-ui-'));
let server, browser, model, finishHeld;
(async () => {
  const requests = [];
  model = http.createServer(async (req,res) => {
    let body = '';
    for await (const chunk of req) body += chunk;
    const messages = JSON.parse(body).messages;
    requests.push(messages);
    const answer = ['交付地点在北门。','按北门安排。','新项目单独执行。','回到会话后收到的答复。'][requests.length-1];
    if (requests.length === 4) await new Promise(resolve => { finishHeld = resolve; });
    res.setHeader('Content-Type','application/json');
    res.end(JSON.stringify({choices:[{finish_reason:'stop',message:{role:'assistant',content:answer}}]}));
  });
  await new Promise(resolve => model.listen(0,'127.0.0.1',resolve));
  const config = path.join(work,'service.json');
  fs.writeFileSync(config,JSON.stringify({model:{api_key:'test',base_url:'http://127.0.0.1:'+model.address().port,model:'test'}}));
  server=spawn(path.join(root,'outputs/harness'),['serve','--workspace',work,'--home',path.join(work,'state'),'--addr','127.0.0.1:0'],{
    env:{PATH:process.env.PATH,TMPDIR:work,HARNESS_CONFIG:config},stdio:['ignore','ignore','pipe']});
  const url=await new Promise((resolve,reject)=>{
    let text='';const timer=setTimeout(()=>reject(Error('server startup timed out')),10000);
    server.stderr.on('data',b=>{text+=b;const hit=text.match(/Local web: (http:\/\/[^\s]+)/);if(hit){clearTimeout(timer);resolve(hit[1]);}});
    server.once('exit',()=>{clearTimeout(timer);reject(Error('server stopped before ready'));});
  });
  browser=await chromium.launch({executablePath:process.env.CHROME_PATH||'/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',headless:true});
  const page=await browser.newPage();const errors=[];page.on('pageerror',e=>errors.push(e.message));
  await page.goto(url);
  await page.waitForFunction(()=>document.querySelector('#project-picker').value==='default');
  async function createProject(name){
    await page.locator('#add-project').click();
    await page.locator('#project-title').fill(name);
    await page.locator('#project-form button[type=submit]').click();
    await page.locator('#project-dialog').waitFor({state:'hidden'});
    return page.locator('#project-picker').inputValue();
  }
  async function ask(goal,answer){
    await page.locator('#goal').fill(goal);await page.locator('#ask').click();
    await page.waitForFunction(answer=>document.querySelector('#run-status').textContent==='已完成'&&document.querySelector('#timeline').textContent.includes(answer),answer);
  }
  const a=await createProject('甲项目');
  await ask('交付地点？','交付地点在北门。');
  const session=await page.locator('#session-list .session-item.selected').getAttribute('data-session-id');assert.ok(session);
  await ask('按刚才的地点继续。','按北门安排。');
  assert.ok(requests[1].some(m=>m.role==='assistant'&&m.content==='交付地点在北门。'));
  await page.reload();await page.waitForFunction(s=>document.querySelector('#session-list .session-item.selected')?.dataset.sessionId===s,session);
  await page.waitForFunction(()=>document.querySelector('#chat-scroll').textContent.includes('按北门安排。'));
  const b=await createProject('乙项目');assert.notEqual(a,b);
  assert.equal((await page.locator('#session-history').textContent()).includes('北门'),false);
  await ask('另外一件事。','新项目单独执行。');
  assert.equal(requests[2].some(m=>String(m.content).includes('北门')),false);
  await page.locator(`#project-list .project-item[data-project-id="${a}"]`).click();
  await page.waitForFunction(s=>Boolean(document.querySelector(`#session-list .session-item[data-session-id="${s}"]`)),session);
  await page.locator(`#session-list .session-item[data-session-id="${session}"]`).click();
  await page.waitForFunction(()=>document.querySelector('#session-history').textContent.includes('按北门安排。'));
  // Keep an actual HTTP model request in flight while leaving and re-entering its session.
  await page.locator('#goal').fill('等我切换后再回答'); await page.locator('#ask').click();
  await page.waitForFunction(()=>!document.querySelector('#cancel').hidden && !document.querySelector('#new-task').disabled);
  await page.locator('#new-task').click();
  await page.waitForFunction(()=>!document.querySelector('#session-list .session-item.selected') && document.querySelector('#conversation').hidden);
  await Promise.all([page.waitForResponse(r=>r.url().includes('/api/tasks?')),page.reload()]);
  await page.waitForFunction(s=>Boolean(document.querySelector(`#session-list .session-item[data-session-id="${s}"]`)),session);
  assert.equal(await page.locator('#conversation').isVisible(),false,'new conversation opened another session');
  await page.locator(`#session-list .session-item[data-session-id="${session}"]`).click();
  await page.locator('#cancel').waitFor({state:'visible',timeout:5000});
  assert.equal(await page.locator('#user-text').textContent(),'等我切换后再回答');
  assert.equal(typeof finishHeld,'function');
  finishHeld();
  await page.waitForFunction(()=>document.querySelector('#timeline').textContent.includes('回到会话后收到的答复。'));
  assert.equal(await page.locator('#model').textContent(),'test');
  assert.deepEqual(errors,[]);assert.equal(requests.length,4);
  console.log('PASS: create two projects; same-session follow-up, reload and transcript, switch projects; fresh conversation stays empty; returning to a running session reattaches; configured model displayed.');
})().catch(e=>{console.error(e);process.exitCode=1;}).finally(async()=>{
  if(finishHeld)finishHeld();
  if(browser)await browser.close();
  if(server&&server.exitCode===null){server.kill('SIGTERM');await new Promise(r=>server.once('exit',r));}
  if(model)await new Promise(r=>model.close(r));
  fs.rmSync(work,{recursive:true,force:true});
});
