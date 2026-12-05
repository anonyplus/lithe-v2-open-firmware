"""Own C fixture parser checks; run only in the isolated lab, under sanitizers."""
import hashlib,json,os,random,socket,struct,subprocess,tempfile
from pathlib import Path

HEADER=struct.Struct('<4sHHQQ16sIHHQII')
assert HEADER.size==64
def header(op=1,seq=1,generation=0,rate=0,channels=0,encoding=0,first=0,frames=0,size=0):
    return HEADER.pack(b'PCM1',1,op,seq,generation,b'\x11'*16,rate,channels,encoding,first,frames,size)

def case(data,expected,reply_effect=None):
    with tempfile.TemporaryDirectory(prefix='pcm-asan-',dir='/tmp') as directory:
        path=directory+'/adapter.sock'
        listener=socket.socket(socket.AF_UNIX);listener.bind(path);listener.listen(1);listener.settimeout(3)
        p=subprocess.Popen(['/adapters/pcm-fixture-asan',path],stdin=subprocess.DEVNULL,
                           stdout=subprocess.PIPE,stderr=subprocess.PIPE,
                           env={'ASAN_OPTIONS':'detect_leaks=1:halt_on_error=1','UBSAN_OPTIONS':'halt_on_error=1'})
        try:
            connection,_=listener.accept();connection.settimeout(3)
            with connection:
                connection.sendall(data);connection.shutdown(socket.SHUT_WR)
                reply=bytearray()
                while True:
                    try:chunk=connection.recv(256)
                    except ConnectionResetError:break
                    if not chunk:break
                    reply.extend(chunk)
                    assert len(reply)<=256,'unbounded fixture reply'
            stdout,stderr=p.communicate(timeout=3)
            assert p.returncode==expected,(p.returncode,expected,stderr[-1500:])
            assert b'ERROR: AddressSanitizer' not in stderr and b'runtime error:' not in stderr
            if reply_effect is not None:
                assert len(reply)>=64 and struct.unpack_from('<H',reply,len(reply)-4)[0]==reply_effect
            return hashlib.sha256(stderr).hexdigest()
        finally:
            if p.poll() is None:p.kill();p.wait(timeout=3)
            listener.close()

checks=[]
for name,data,code in [
    ('bad_magic',b'BAD!'+header()[4:],3),('partial_header',header()[:31],2),
    ('wrong_version',header()[:4]+b'\x02\x00'+header()[6:],3),
    ('oversize_payload',header(op=3,generation=1,rate=44100,channels=2,encoding=1,frames=4096,size=65537),3),
    ('partial_frame',header(op=3,generation=1,rate=44100,channels=2,encoding=1,frames=2,size=7),3),
    ('truncated_payload',header(op=3,generation=1,rate=44100,channels=2,encoding=1,frames=2,size=8)+b'\x00\x01',2),
    ('unsupported_format',header(op=2,generation=1,rate=12345,channels=2,encoding=1),3),
    ('duplicate_sequence',header()+header(),3),
]:
    checks.append({'case':name,'stderr_sha256':case(data,code)})
open_header=header(op=2,seq=2,generation=1,rate=44100,channels=2,encoding=1)
checks.append({'case':'stale_generation','stderr_sha256':case(header()+open_header+header(op=3,seq=3,generation=2,rate=44100,channels=2,encoding=1,frames=1,size=4)+b'\0'*4,0,4)})
checks.append({'case':'wrong_frame_offset','stderr_sha256':case(header()+open_header+header(op=3,seq=3,generation=1,rate=44100,channels=2,encoding=1,first=9,frames=1,size=4)+b'\0'*4,0,4)})
rng=random.Random(20261102)
for i in range(64):
    if i%4==0:
        packet=header(op=rng.randrange(5,65536),seq=i+1)
    elif i%4==1:
        channels=rng.randrange(1,9);encoding=rng.randrange(1,4);frames=rng.randrange(1,4097)
        packet=header(op=3,generation=1,rate=48000,channels=channels,encoding=encoding,frames=frames,size=frames*channels*(encoding+1)+1)
    elif i%4==2:
        packet=header(op=2,generation=1,rate=44100,channels=rng.randrange(9,65536),encoding=1)
    else:
        packet=header(rate=rng.randrange(1,192001))
    checks.append({'case':'mutated_header_'+str(i),'stderr_sha256':case(packet,3)})
print(json.dumps({'scope':'native C fixture ASan/UBSan parser and ownership checks only','checks':checks,'passed':len(checks)}))
