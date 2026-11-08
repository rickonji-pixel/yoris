package harness

import (
	"context"
	"encoding/json"
	"fmt"
)

func fixtureReview(_ context.Context, in ReviewInput) Decision {
	action := Allow
	if in.Effect == EffectDestructive {
		action = Ask
	}
	return Decision{Action: action, Source: "model", Reason: "fixture reviewer"}
}

// Test-only shim lets existing business/fault snippets exercise a real MCP connection.
// The legacy envelope below is never used by the production transport.
func fixtureServerPrefix(script string) string {
	code, _ := json.Marshal(script)
	return fmt.Sprintf(`import sys,json,os,time,subprocess,io
script=%s
manifest=json.load(open('plugin.json'))
def send(i,result):
 print(json.dumps({'jsonrpc':'2.0','id':i,'result':result}),flush=True)
class Capture:
 def __init__(self): self.text=''
 def write(self,s):
  self.text+=s
  if len(self.text)>1024*1024:
   sys.__stdout__.write(self.text);sys.__stdout__.flush()
  return len(s)
 def flush(self): pass
for line in sys.stdin:
 msg=json.loads(line); method=msg.get('method'); i=msg.get('id')
 if 'id' not in msg: continue
 if method=='initialize':
  send(i,{'protocolVersion':'2025-06-18','capabilities':{'tools':{}},'serverInfo':{'name':'test','version':'1'}})
 elif method=='tools/list':
  ts=[]
  for t in manifest['tools']:
   effect=t.get('effect','unknown'); a={}
   if effect=='read': a={'readOnlyHint':True}
   elif effect in ('write','destructive'): a={'destructiveHint':effect=='destructive'}
   ts.append({'name':t['name'],'description':t['description'],'inputSchema':t['input_schema'],'annotations':a})
  send(i,{'tools':ts})
 elif method=='tools/call':
  p=msg['params'];r={'protocol_version':1,'call_id':str(i),'tool':p['name'],'arguments':p.get('arguments',{}),'config':json.loads(os.environ['HARNESS_PLUGIN_CONFIG']),'workspace':os.environ['HARNESS_WORKSPACE']}
  cap=Capture();sys.stdout=cap
  exec(script)
  sys.stdout=sys.__stdout__
  try:
   def strict_pairs(items):
    out={}
    for key,value in items:
     assert key not in out
     out[key]=value
    return out
   v=json.loads(cap.text,object_pairs_hook=strict_pairs)
   assert v.get('call_id')==str(i) and type(v['ok'])==bool and v['protocol_version']==1
   result=v['result'] if v['ok'] else {'error':v['error']}
   send(i,{'content':[{'type':'text','text':json.dumps(result)}],'structuredContent':result,'isError':not v['ok']})
  except Exception:
   print('invalid-test-response',flush=True)
 elif method=='ping': send(i,{})
`, string(code))
}
