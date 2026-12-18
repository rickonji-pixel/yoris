(() => {
  'use strict';
  function applyTheme(theme) {
    if (theme === 'dark') document.documentElement.dataset.theme = 'dark';
    else delete document.documentElement.dataset.theme;
    try { localStorage.setItem('yoris.theme', theme); } catch (_) {}
  }
  try { if (localStorage.getItem('yoris.theme') === 'dark') applyTheme('dark'); } catch (_) {}
  const $ = id => document.getElementById(id);
  if ($('theme-toggle')) $('theme-toggle').addEventListener('click', () => applyTheme(document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark'));
  const state = {token:'', rows:[], probes:new Map(), revision:0, preview:null, uploading:false, installing:false};
  const el = (tag,cls,text) => {const n=document.createElement(tag);if(cls)n.className=cls;if(text!==undefined)n.textContent=text;return n;};
  const notice = (id,text) => {$(id).textContent=text;$(id).hidden=!text;};
  async function api(path,options={}) {
    const headers={'X-Harness-Token':state.token,...options.headers}; let body=options.body;
    if (body && !(body instanceof FormData)) {headers['Content-Type']='application/json';body=JSON.stringify(body);}
    const r=await fetch(path,{...options,body,headers,cache:'no-store'});
    const v=WireJSON.parse(await r.text());if(!r.ok)throw new Error(v.error||`HTTP ${r.status}`);return v;
  }
  function details(title,key){const d=el('details');d.dataset.key=key;d.append(el('summary','',title));return d;}
  function row(dl,label,value){dl.append(el('dt','',label),el('dd','',value));}
  async function change(button,action){button.disabled=true;notice('error','');try{await action();await load();}catch(e){notice('error',e.message);}finally{button.disabled=false;}}
  function configFields(card,service) {
    const p=service.plugin,m=p.manifest,schema=m.config_schema||{};
    const d=details('配置与启动信息',`${service.id}:config`);
    const dl=el('dl');row(dl,'服务标识',service.id);row(dl,'版本',m.version);row(dl,'启动方式',(m.entry||[]).join(' '));d.append(dl);
    const required=new Set(schema.required||[]);
    for(const [key,property] of Object.entries(schema.properties||{})){
      const form=el('form','config-row'),label=el('label','',`${key}${required.has(key)?'（必填）':''}`),group=el('div','config-input');
      const current=p.config[key],values=Array.isArray(property.enum)?property.enum:property.type==='boolean'?[true,false]:null;
      let input;
      if(values){input=el('select');input.append(new Option('请选择',''));values.forEach((v,i)=>input.append(new Option(WireJSON.display(v),String(i))));input.value=current===undefined?'':String(values.findIndex(v=>JSON.stringify(v)===JSON.stringify(current)));}
      else {input=el('input');input.type=property.type==='string'?(/secret|token|password|api.?key/i.test(key)?'password':'text'):'number';input.autocomplete='off';if(input.type==='number')input.step=property.type==='integer'?'1':'any';if(current!==undefined)input.value=WireJSON.display(current);}
      input.id=`cfg-${service.id}-${key}`;input.required=required.has(key);label.htmlFor=input.id;
      const save=el('button','','保存');save.type='submit';group.append(input,save);form.append(label,group);
      if(property.description)form.append(el('p','help',property.description));
      form.addEventListener('submit',e=>{e.preventDefault();let value;
        try {if(values){if(input.value==='')throw new Error('请选择配置值');value=values[Number(input.value)];}
        else if(property.type==='string')value=input.value;
        else {if(input.value.trim()==='')throw new Error('请输入数字');value=WireJSON.number(input.value);}}
        catch(error){notice('error',error.message);return;}
        change(save,async()=>{await api('/api/plugins/config',{method:'POST',body:{plugin_id:service.id,key,value}});notice('notice',`${m.name} 的配置已保存，请重新检查连接。`);});
      });d.append(form);
    }
    if(!Object.keys(schema.properties||{}).length)d.append(el('p','help','此服务没有额外配置项。'));
    d.append(el('p','help','修改配置可能使当前任务中的待执行调用失效；新任务使用新配置。'));
    card.append(d);
  }
  function toolList(card,service,probe){
    const checked=probe?.result,tools=checked?.tools||service.plugin?.manifest.tools||[];
    const d=details(`工具 · ${tools.length} 项${checked?'':'（安装包声明，未检查）'}`,`${service.id}:tools`);
    if(!tools.length)d.append(el('p','help',checked?'此服务未返回工具。':'检查连接后获取服务实际提供的工具。'));
    for(const tool of tools){
      const item=el('section','tool');item.append(el('strong','',tool.name),el('p','',tool.description||'未提供说明'));
      const a=tool.annotations||{},hints=el('div','hints');
      const flags=[['readOnlyHint','只读'],['destructiveHint','可能破坏数据'],['idempotentHint','重复调用无额外副作用'],['openWorldHint','可与外部系统交互']];
      for(const [key,label] of flags)if(Object.hasOwn(a,key))hints.append(el('span','',`${label}：${a[key]?'是':'否'}`));
      if(!hints.children.length)hints.append(el('span','','未提供行为标记'));item.append(hints);
      const schema=details('查看参数与行为声明',`${service.id}:${tool.name}:schema`);schema.append(el('pre','',JSON.stringify({inputSchema:tool.input_schema,annotations:tool.annotations||{}},null,2)));item.append(schema);d.append(item);
    }
    d.append(el('p','help','行为标记来自服务自身，用于审批参考，不代表已验证的安全保证。'));card.append(d);
  }
  function card(service){
    const p=service.plugin,m=p?.manifest||{},probe=state.probes.get(service.id),card=el('article','server');card.dataset.id=service.id;
    const head=el('div','server-head'),name=el('div');name.append(el('h3','',m.name||service.id),el('span','server-id',`${service.id} · ${m.transport||'配置异常'}`));
    head.append(el('span','server-icon','⊞'),name,el('span',`badge ${service.enabled?'enabled':''}`,service.enabled?'已启用':'已禁用'));card.append(head,el('p','description',m.description||'无法读取服务配置，请检查安装文件。'));
    const actions=el('div','server-actions'),check=el('button','',probe?.pending?'检查中…':'检查连接');check.disabled=!!service.error||!!probe?.pending;check.setAttribute('aria-label',`检查连接 ${service.id}`);
    check.onclick=()=>checkServer(service.id);const toggle=el('button','',service.enabled?'禁用':'启用');toggle.disabled=!!service.error&&!service.enabled;toggle.setAttribute('aria-label',`${service.enabled?'禁用':'启用'} ${service.id}`);
    toggle.onclick=()=>change(toggle,async()=>{await api('/api/plugins/enable',{method:'POST',body:{plugin_id:service.id,enabled:!service.enabled}});notice('notice',`${m.name||service.id} 已${service.enabled?'禁用':'启用'}。`);});
    actions.append(check,el('span','spacer'),toggle);card.append(actions);
    let status='尚未检查连接',cls='';
    if(service.error){status=`配置异常：${service.error}`;cls='failed';}
    else if(probe?.pending)status='正在握手并获取工具列表…';
    else if(probe?.error){status=`连接检查失败：${probe.error}`;cls='failed';}
    else if(probe?.result){const r=probe.result;status=`检查通过 · ${r.tools.length} 个工具 · ${r.milliseconds} ms · ${new Date(r.checked_at).toLocaleTimeString('zh-CN',{hour12:false})}`;cls='ok';}
    card.append(el('div',`check-state ${cls}`,status));
    if(p){configFields(card,service);toolList(card,service,probe);}return card;
  }
  function render(){
    const drafts = new Map([...$('servers').querySelectorAll('.config-input input, .config-input select')].map(input => [input.id, input.value]));
    const focused = document.activeElement?.id;
    const opened=new Set([...$('servers').querySelectorAll('details[open]')].map(d=>d.dataset.key));
    const query=$('search').value.trim().toLowerCase(),filter=$('filter').value;
    const rows=state.rows.filter(r=>{const probe=state.probes.get(r.id);const text=JSON.stringify([r.id,r.plugin?.manifest,probe?.result?.tools]).toLowerCase();return (!query||text.includes(query))&&(filter==='all'||(filter==='enabled'&&r.enabled)||(filter==='disabled'&&!r.enabled)||(filter==='failed'&&(r.error||probe?.error)));});
    $('servers').replaceChildren(...rows.map(card));if(!rows.length)$('servers').append(el('div','empty',state.rows.length?'没有符合条件的服务。':'还没有安装服务，点击右上角添加。'));
    $('servers').querySelectorAll('details').forEach(d=>{d.open=opened.has(d.dataset.key);});
    for (const [id,value] of drafts) {const input=document.getElementById(id);if(input)input.value=value;}
    if (focused && document.getElementById(focused)) document.getElementById(focused).focus({preventScroll:true});
    $('total-count').textContent=state.rows.length;$('enabled-count').textContent=state.rows.filter(r=>r.enabled).length;$('checked-count').textContent=state.rows.filter(r=>state.probes.get(r.id)?.result).length;
  }
  async function checkServer(id){
    const revision=state.revision;state.probes.set(id,{pending:true});render();
    try{const result=await api('/api/mcp/check',{method:'POST',body:{id}});if(revision===state.revision)state.probes.set(id,{result});}
    catch(e){if(revision===state.revision)state.probes.set(id,{error:e.message});}
    finally{if(revision===state.revision)render();}
  }
  async function load(){
    const revision=++state.revision;$('refresh').disabled=true;notice('error','');state.probes.clear();
    try{const rows=await api('/api/mcp/servers');if(revision!==state.revision)return;if(!Array.isArray(rows))throw new Error('服务列表格式无效');state.rows=rows;$('servers').replaceChildren();render();}
    catch(e){if(revision===state.revision){notice('error',`读取失败：${e.message}`);$('servers').replaceChildren(el('div','empty','未能读取最新状态，请刷新重试。'));}}
    finally{if(revision===state.revision)$('refresh').disabled=false;}
  }
  function clearPreview(){state.preview=null;$('preview').hidden=true;$('trust').checked=false;$('install').disabled=true;}
  function syncImport(){const busy=state.uploading||state.installing;$('package').disabled=busy;$('preview-button').disabled=busy;$('trust').disabled=busy;$('install').disabled=busy||!state.preview||!$('trust').checked;$('close-add').disabled=busy;}
  $('upload-form').addEventListener('submit',async e=>{
    e.preventDefault();if(state.uploading||state.installing)return;clearPreview();notice('import-error','');state.uploading=true;syncImport();
    try{const data=new FormData();data.append('file',$('package').files[0]);const result=await api('/api/plugins/preview',{method:'POST',body:data});state.preview=result;const m=result.manifest;$('preview-title').textContent=m.name;$('preview-description').textContent=m.description;const dl=$('preview-meta');dl.replaceChildren();row(dl,'标识',m.id);row(dl,'版本',m.version);row(dl,'传输',m.transport);row(dl,'启动方式',m.entry.join(' '));row(dl,'工具发现','启用后通过连接检查获取实际工具列表');$('preview').hidden=false;}
    catch(error){notice('import-error',error.message);}finally{state.uploading=false;syncImport();}
  });
  $('install').onclick=async()=>{
    if(!state.preview||!$('trust').checked||state.installing)return;state.installing=true;syncImport();notice('import-error','');
    try{const result=await api('/api/plugins/install',{method:'POST',body:{preview_id:state.preview.id,trust:true}});$('add-dialog').close();clearPreview();$('package').value='';notice('notice',`${result.id} 已安装，默认禁用。请核对配置后启用。`);await load();}
    catch(e){notice('import-error',e.message);}finally{state.installing=false;syncImport();}
  };
  $('add-service').onclick=()=>{$('add-dialog').showModal();};$('close-add').onclick=()=>{$('add-dialog').close();};
  $('add-dialog').addEventListener('cancel',e=>{if(state.installing||state.uploading)e.preventDefault();});
  $('package').onchange=()=>{clearPreview();notice('import-error','');};$('trust').onchange=syncImport;
  $('search').oninput=render;$('filter').onchange=render;$('refresh').onclick=load;
  (async()=>{try{const b=await api('/api/bootstrap');state.token=b.token;if(!state.token)throw new Error('缺少应用令牌');$('workspace').textContent=b.workspace;$('connection').textContent='已连接本地服务';$('add-service').disabled=false;await load();}catch(e){$('connection').textContent='连接失败';notice('error',e.message);}})();
})();
