import json, os, subprocess, sys, tempfile, urllib.request, urllib.error
from contextlib import contextmanager
@contextmanager
def studio(exe,data):
  proc=subprocess.Popen([exe],env={**os.environ,'NOVEL_STUDIO_DATA':data,'NOVEL_STUDIO_NO_BROWSER':'1'},stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True)
  root=proc.stdout.readline().strip()
  if not root: raise RuntimeError(proc.stderr.read())
  key=root.strip('/').split('/')[-1]
  def req(method='GET',doc=None,path='project',valid=True,code=200):
    b=json.dumps(doc,ensure_ascii=False).encode() if doc is not None else None
    headers={'Content-Type':'application/json'}
    if valid: headers['X-Studio-Key']=key
    try:
      with urllib.request.urlopen(urllib.request.Request(root+path,data=b,headers=headers,method=method),timeout=5) as response:
        assert response.status==code, (response.status,code)
        return response.read()
    except urllib.error.HTTPError as e:
      assert e.code==code, (e.code,code,e.read())
  try: yield req
  finally:
    proc.terminate()
    proc.wait(timeout=5)
with tempfile.TemporaryDirectory() as tmp:
  a=os.path.join(tmp,'original-device')
  b=os.path.join(tmp,'separate-device')
  text='\ufeff第一章\r\n\r\n龙尘坐起。\n'
  role={'name':'龙尘','look':'深色衣袍','voice':'平静','reference':'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAACklEQVR42mNgAAAAAgABSK+kcQAAAABJRU5ErkJggg=='}
  def payload(first=False,second=False,approved=True):
    return {'version':1,'title':'换机验证','source':text,
      'segments':[{'text':'\ufeff第一章\r\n\r\n','prompt':'','reviewed':first},{'text':'龙尘坐起。\n','prompt':'古屋中景','reviewed':second}],
      'roles':[role],'rolesApproved':approved}
  with studio(sys.argv[1],a) as req:
    assert '成片流程开发版' in req(path='',valid=False).decode()
    assert json.loads(req()) is None
    req(valid=False,code=403)
    req('PUT',payload(second=True),code=400)
    req('PUT',payload(first=True,approved=False),code=400)
    broken=payload();broken['segments'][0]['text']='第一章'
    req('PUT',broken,code=400)
    req('PUT',payload(),code=204)
    req('PUT',payload(first=True),code=204)
    export=req()
  with studio(sys.argv[1],a) as req:
    assert req()==export
  with studio(sys.argv[1],b) as req:
    assert json.loads(req()) is None
    req('PUT',json.loads(export),code=204)
    assert json.loads(req())==payload(first=True)
    req('PUT',payload(first=True,second=True),code=204)
    assert json.loads(req())==payload(first=True,second=True)
print('PASS: preserves exact source, enforces role approval and review order, restart persistence, separate data-directory transfer and resume')
