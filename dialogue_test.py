"""Runs real local Piper and FFmpeg. Optional mock Comfy tests the interface, not lip-sync inference."""
import hashlib, json, os, pathlib, subprocess, sys, tempfile, urllib.request, urllib.error
from contextlib import contextmanager, nullcontext

@contextmanager
def studio(exe,env):
    proc=subprocess.Popen([exe],env={**os.environ,**env,'NOVEL_STUDIO_NO_BROWSER':'1'},stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True)
    root=proc.stdout.readline().strip()
    if not root: raise RuntimeError(proc.stderr.read())
    key=root.strip('/').split('/')[-1]
    def req(path,method='GET',doc=None,want=200,contains=None):
        body=json.dumps(doc,ensure_ascii=False).encode() if isinstance(doc,dict) else doc
        headers={'X-Studio-Key':key,'Content-Type':'application/json' if isinstance(doc,dict) else 'application/octet-stream'}
        try:
            with urllib.request.urlopen(urllib.request.Request(root+path,data=body,headers=headers,method=method),timeout=150) as r:
                assert r.status==want,(r.status,want)
                return r.read()
        except urllib.error.HTTPError as e:
            b=e.read().decode()
            assert e.code==want and (not contains or contains in b),(path,e.code,b)
    try: yield req
    finally: proc.terminate();proc.wait(timeout=8)

def main(exe,piper,voices,model):
    with (nullcontext(os.environ["NOVEL_STUDIO_TEST_DIR"]) if os.getenv("NOVEL_STUDIO_TEST_DIR") else tempfile.TemporaryDirectory()) as d:
        root=pathlib.Path(d)
        raw='龙尘问：“这扇门，为什么开着？”他停了一下，又说：“我们进去吧。”'
        role={'name':'龙尘','look':'深色衣袍','voice':'安静','reference':'','voiceModel':model}
        lines=[{'role':'龙尘','text':'这扇门，为什么开着？'},{'role':'龙尘','text':'我们进去吧。'}]
        project={'version':1,'title':'原著配音测试','source':raw,'roles':[role],'rolesApproved':False,'segments':[{'text':raw,'prompt':'古屋门边','reviewed':False,'dialogue':lines}]}
        env={'NOVEL_STUDIO_DATA':d,'NOVEL_STUDIO_PIPER':piper,'NOVEL_STUDIO_VOICES':voices}
        with studio(exe,env) as call:
            call('project','PUT',project,204)
            saved=json.loads(call('project'));assert saved['source']==raw
            sealed=json.loads(call('production/seal-voices','POST',b'{}'))
            assert len(sealed['龙尘'])==64
            role['voiceSeal']=sealed['龙尘']
            project['rolesApproved']=True;project['segments'][0]['reviewed']=True
            call('project','PUT',project,204)
            lines[0]['text']='无中生有的台词。'
            call('project','PUT',project,400,'对白不是本镜原文')
            lines[0]['text']='这扇门，为什么开着？'
            call('production/upload?shot=0','POST',b'not a video',400,'试听批准')
            role['voiceSeal']='0'*64
            call('project','PUT',project,204)
            call('production/dialogue?shot=0','POST',b'',400,'确认时不一致')
            role['voiceSeal']=sealed['龙尘']
            call('project','PUT',project,204)
            speech=json.loads(call('production/dialogue?shot=0','POST',b''))
            assert speech['seconds']>1.5 and not speech['approved']
            wav=call('production/dialogue-audio?shot=0')
            assert wav[:4]==b'RIFF' and hashlib.sha256(wav).hexdigest()==speech['digest']
            call('production/dialogue-approve?shot=0','POST',{'digest':'incorrect'},400,'当前文件不同')
            call('production/dialogue-approve?shot=0','POST',{'digest':speech['digest']},204)
            short=root/'too-short.mp4'
            source=root/'engine-fixture.mp4'
            for f,dur in [(short,0.75),(source,speech['seconds']+0.45)]:
                subprocess.run(['ffmpeg','-v','error','-y','-f','lavfi','-i',f'testsrc2=size=1280x720:rate=24:duration={dur}','-an','-c:v','libx264','-threads','2','-preset','ultrafast',str(f)],check=True)
            call('production/upload?shot=0','POST',short.read_bytes(),400,'拒绝截断台词')
            item=json.loads(call('production/upload?shot=0','POST',source.read_bytes()))
            assert item['voiceDigest']==speech['digest'] and item['media']['audioCodec']=='aac'
            review={k:True for k in ['Original','Identity','Motion','Lips','Sound']}
            review['Lips']=False
            call('production/accept?shot=0','POST',review,400,'逐项确认')
            review['Lips']=True
            # Unit acceptance is simulated; the color-bar fixture never proves real lip-sync.
            call('production/accept?shot=0','POST',review,204)
            result=json.loads(call('production/final','POST',b''))
            assert result['width']==1280 and result['height']==720 and result['audioCodec']=='aac'
            video=call('production/final')
            assert len(video)>20000
            print('PASS: real two-line Mandarin Piper WAV',round(speech['seconds'],2),'seconds; fixed model seal, exact source, too-short clip blocked, WAV into QA MP4. Visual lip-sync was not tested.')
if __name__=='__main__':main(*sys.argv[1:5])
