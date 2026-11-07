// Opt-in real Chrome smoke; only temporary installations and synthetic files are changed.
const assert=require('node:assert/strict'),fs=require('node:fs'),path=require('node:path');
const {spawn,execFileSync}=require('node:child_process');
const {chromium}=require(process.env.PLAYWRIGHT_MODULE||'playwright');
const root=path.resolve(__dirname,'..'),work=fs.mkdtempSync(path.join(root,'.work','mcp-ui-'));
const binary=path.join(root,'outputs/harness');
const env={PATH:process.env.PATH,LANG:process.env.LANG||'en_US.UTF-8',TMPDIR:work};
const common=['--workspace',work,'--home',path.join(work,'state')];
let server,browser;
(async()=>{
 for(const id of ['workspace','reports']){execFileSync(binary,[...common,'install',path.join(root,'plugins',id),'--trust'],{env,stdio:'ignore'});execFileSync(binary,[...common,'enable',id],{env,stdio:'ignore'});}
 fs.mkdirSync(path.join(work,'examples','workspace'),{recursive:true});fs.writeFileSync(path.join(work,'examples','workspace','test.md'),'Synthetic MCP UI test');
 server=spawn(binary,[...common,'serve','--addr','127.0.0.1:0'],{env,stdio:['ignore','ignore','pipe']});
 const url=await new Promise((resolve,reject)=>{let output='';const timer=setTimeout(()=>reject(new Error('server startup timeout')),10000);server.stderr.on('data',data=>{output+=data;const m=output.match(/Local web: (http:\/\/[^\s]+)/);if(m){clearTimeout(timer);resolve(m[1]);}});server.once('exit',()=>{clearTimeout(timer);reject(new Error('server exited before startup'));});});
 browser=await chromium.launch({executablePath:process.env.CHROME_PATH||'/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',headless:true});
 const page=await browser.newPage({viewport:{width:1440,height:1000}});const errors=[];page.on('pageerror',error=>errors.push(error.message));
 await page.goto(url+'/mcp');await page.locator('.server').first().waitFor();assert.equal(await page.locator('.server').count(),2);
 const workspace=page.locator('.server[data-id="workspace"]');
 await workspace.getByRole('button',{name:'检查连接 workspace'}).click();await workspace.locator('.check-state.ok').waitFor();assert.match(await workspace.locator('.check-state').innerText(),/2 个工具/);
 await workspace.getByText('工具 · 2 项',{exact:true}).click();assert.match(await workspace.innerText(),/search/);
 await workspace.getByText('配置与启动信息',{exact:true}).click();await page.locator('#cfg-workspace-root').fill('examples/workspace');
 await workspace.getByRole('button',{name:'保存',exact:true}).click();await page.getByRole('status').filter({hasText:'配置已保存'}).waitFor();
 await workspace.getByRole('button',{name:'禁用 workspace'}).click();await workspace.getByRole('button',{name:'启用 workspace'}).waitFor();
 await workspace.getByRole('button',{name:'启用 workspace'}).click();await workspace.getByRole('button',{name:'禁用 workspace'}).waitFor();
 await page.getByRole('button',{name:'＋ 添加服务'}).click();await page.locator('#package').setInputFiles(path.join(root,'internal/webapp/static/example-plugin.zip'));
 await page.getByRole('button',{name:'预览安装包'}).click();await page.locator('#preview').waitFor({state:'visible'});
 assert.equal(await page.getByRole('button',{name:'安装服务',exact:true}).isDisabled(),true);
 await page.locator('#trust').check();await page.getByRole('button',{name:'安装服务',exact:true}).click();
 const echo=page.locator('.server[data-id="echo"]');await echo.waitFor();assert.match(await echo.locator('.badge').innerText(),/已禁用/);
 await echo.getByRole('button',{name:'启用 echo'}).click();await echo.getByRole('button',{name:'禁用 echo'}).waitFor();
 await echo.getByRole('button',{name:'检查连接 echo'}).click();await echo.locator('.check-state.ok').waitFor();
 // Broken code is displayed as one failed check; another server still works.
 fs.writeFileSync(path.join(work,'state/plugins/reports/main.py'),"raise RuntimeError('synthetic failure')\n");
 await page.getByRole('button',{name:'检查连接 reports'}).click();await page.locator('.server[data-id="reports"] .check-state.failed').waitFor();
 await workspace.getByRole('button',{name:'检查连接 workspace'}).click();await workspace.locator('.check-state.ok').waitFor();
 await page.getByRole('searchbox').fill('echo');assert.equal(await page.locator('.server').count(),1);await page.getByRole('searchbox').fill('');
 fs.mkdirSync(path.join(root,'.work/mcp-page'),{recursive:true});
 await page.screenshot({path:path.join(root,'.work/mcp-page/desktop.png'),fullPage:true});
 await page.setViewportSize({width:390,height:844});assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),true);
 await page.screenshot({path:path.join(root,'.work/mcp-page/mobile.png'),fullPage:true});
 assert.deepEqual(errors,[]);
 await page.goto(url+'/');assert.equal(await page.getByRole('link',{name:/MCP 服务/}).getAttribute('href'),'/mcp');
 console.log('PASS: real Chrome management page, check/config/toggle/ZIP trust/install/search/failure isolation/mobile, no JS errors.');
})().catch(e=>{console.error(e);process.exitCode=1;}).finally(async()=>{if(browser)await browser.close();if(server&&!server.killed){server.kill('SIGTERM');await new Promise(resolve=>server.once('exit',resolve));}fs.rmSync(work,{recursive:true,force:true});});
