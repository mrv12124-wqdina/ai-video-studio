"""Media acceptance integration. Test patterns and tones are fixtures, never creative results."""
import hashlib,json,os, pathlib, subprocess, sys, tempfile, urllib.error, urllib.request

def run(args):
    return subprocess.check_output(args, stderr=subprocess.STDOUT)

def fixture(path, size='1280x720', audio='sine=frequency=360:duration=1.1', video_len='1.1'):
    args=['ffmpeg','-hide_banner','-loglevel','error','-y','-f','lavfi','-i',f'testsrc2=size={size}:rate=24:duration={video_len}']
    if audio: args.extend(['-f','lavfi','-i',audio,'-c:a','aac'])
    args+=['-c:v','libx264','-threads','2','-preset','ultrafast','-pix_fmt','yuv420p',str(path)]
    run(args)

def test(exe, working):
    root=pathlib.Path(working)
    demo=root/'usable.mp4'
    low=root/'low.mp4'
    missing=root/'no-audio.mp4'
    silent=root/'silent.mp4'
    skewed=root/'skewed.mp4'
    music=root/'music.wav'
    fixture(demo)
    fixture(low,'640x360')
    fixture(missing,audio=None)
    fixture(silent,audio='anullsrc=r=48000:cl=mono:d=1.1')
    fixture(skewed,audio='sine=frequency=420:duration=0.3')
    run(['ffmpeg','-hide_banner','-loglevel','error','-y','-f','lavfi','-i','sine=frequency=220:duration=0.5',str(music)])
    project={'version':1,'title':'test','source':'起身。\r\n转身。\n','roles':[],
             'rolesApproved':True,'segments':[{'text':'起身。\r\n','prompt':'画面一','reviewed':True},{'text':'转身。\n','prompt':'画面二','reviewed':True}]}
    state=root/'data'
    env={**os.environ,'NOVEL_STUDIO_NO_BROWSER':'1','NOVEL_STUDIO_DATA':str(state)}
    def start(): return subprocess.Popen([exe],env=env,stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True)
    proc=start()
    def setup(p):
        url=p.stdout.readline().strip()
        if not url: raise RuntimeError(p.stderr.read())
        return url,url.strip('/').split('/')[-1]
    url,key=setup(proc)
    def call(path, method='GET', content=None, valid=200, ex=None, headers=None):
        h={'X-Studio-Key':key,**(headers or {})}
        if isinstance(content,dict):
            h['Content-Type']='application/json'
            content=json.dumps(content,ensure_ascii=False).encode('utf-8')
        req=urllib.request.Request(url+path,headers=h,method=method,data=content)
        try:
            with urllib.request.urlopen(req,timeout=120) as r:
                assert r.status==valid,(path,r.status,r.read())
                return r.read()
        except urllib.error.HTTPError as e:
            b=e.read().decode()
            assert e.code==valid,(path,e.code,b)
            if ex: assert ex in b,(ex,b)
    try:
        call('project','PUT',project,204)
        call('production/final','POST',b'',400,'未通过成片验收')
        demo_bytes=demo.read_bytes()
        call('production/upload?shot=1','POST',b'test',400,'第 1 镜未验收')
        for f,msg in [(low,'未达到 720p'),(missing,'没有可用音轨'),(silent,'接近静音'),(skewed,'相差超过')]:
            call('production/upload?shot=0','POST',f.read_bytes(),400,msg)
        ret=json.loads(call('production/upload?shot=0','POST',demo_bytes))
        assert ret['media']['height']==720 and not ret['accepted']
        assert hashlib.sha256(call('production/preview?shot=0')).hexdigest()==ret['digest']
        manual={'Original':True,'Identity':True,'Motion':True,'Lips':True,'Sound':True}
        call('production/accept?shot=0','POST',{**manual,'Lips':False},400,'逐项确认')
        call('production/accept?shot=0','POST',manual,204)
        call('production/upload?shot=1','POST',demo_bytes)
        call('production/accept?shot=1','POST',manual,204)
        for bed,hn in [(b'',{}),(music.read_bytes(),{'X-Studio-Music':'wav'})]:
            info=json.loads(call('production/final','POST',bed,headers=hn))
            assert info['width']==1280 and info['height']==720 and info['videoCodec']=='h264' and info['audioCodec']=='aac' and info['seconds']>2
            (root/'output.mp4').write_bytes(call('production/final'))
            raw=run(['ffprobe','-v','error','-show_entries','stream=codec_name,width,height,codec_type','-of','json',str(root/'output.mp4')])
            assert {s['codec_name'] for s in json.loads(raw)['streams']}=={'aac','h264'}
        proc.terminate();proc.wait(5)
        proc=start();url,key=setup(proc)
        assert all(r['accepted'] for r in json.loads(call('production/status')))
        call('production/unaccept?shot=1','POST',b'',204)
        assert [r['accepted'] for r in json.loads(call('production/status'))]==[True,False]
        project['segments'][1]['prompt']='修改第二镜'
        call('project','PUT',project,204)
        assert [bool(r['digest']) for r in json.loads(call('production/status'))]==[True,False]
        call('production/final','GET',valid=400,ex='未通过成片验收')
    finally:
        proc.terminate();proc.wait(5)
    print('PASS: real FFmpeg export and music mix; rejects low resolution, missing/silent audio, timing mismatch; human acceptance and resume, including stale or rejected shots.')
if __name__=='__main__':
    if len(sys.argv)>2:
        pathlib.Path(sys.argv[2]).mkdir(parents=True,exist_ok=True)
        test(sys.argv[1],sys.argv[2])
    else:
        with tempfile.TemporaryDirectory() as d:
            test(sys.argv[1],d)
