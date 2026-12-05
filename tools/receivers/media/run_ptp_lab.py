from pathlib import Path
import json,re,subprocess,sys,time

stage, image, network, receiver, sender, mode = sys.argv[1:]
stage=Path(stage)
if mode not in {"modern", "legacy", "modern-scheduled", "legacy-scheduled", "modern-group", "legacy-group", "legacy-alsa", "legacy-priming"}:
    raise SystemExit("invalid receiver lab mode")
use_legacy=mode.startswith("legacy")
alsa=mode=="legacy-alsa"
group=mode.endswith("-group")
priming=mode=="legacy-priming"
scheduled=group or priming or mode.endswith("-scheduled")
receivers={receiver:"192.0.2.2"}
if group:
    receivers[receiver+"-peer"]="192.0.2.4"
label="project=speaker-ap2-ptp"
def docker(*args, timeout=35, check=True):
    r=subprocess.run(["docker",*args],text=True,capture_output=True,timeout=timeout)
    if check and r.returncode:
        raise RuntimeError(f"{args[0]} exited {r.returncode}: {r.stderr[-2400:]}")
    return r.stdout.strip()

def status(name):
    return json.loads(docker("inspect","--format","{{json .State}}",name))

result={}
created=[]
try:
    docker("network","create","--driver","bridge","--internal","--ipv6=false","--subnet","192.0.2.0/29",
           "--opt","com.docker.network.bridge.gateway_mode_ipv4=isolated","--label",label,network)
    created.append(("network",network))
    info=json.loads(docker("network","inspect",network))[0]
    assert info["Internal"] and not info["EnableIPv6"]
    assert info["Options"]["com.docker.network.bridge.gateway_mode_ipv4"]=="isolated"
    result["network"]={"internal":True,"ipv6":False,"gateway_mode":"isolated","subnet":"192.0.2.0/29",
                       "published_ports":False}
    common=["--read-only","--cap-drop","ALL","--security-opt","no-new-privileges","--user","101:102",
            "--pids-limit","128","--memory","768m","--cpus","1","--network",network,
            "--sysctl","net.ipv6.conf.all.disable_ipv6=1","--label",label,
            "--mount",f"type=bind,src={stage},dst=/inputs,readonly"]
    receiver_steps=""
    if use_legacy:
        receiver_steps+="sh /inputs/build_nqptp.sh >/tmp/ptp-nqptp-build.log 2>&1 || { tail -n 35 /tmp/ptp-nqptp-build.log >&2; exit 1; }; "
        receiver_steps+="sh /inputs/build_shairport.sh >/tmp/ptp-shairport-build.log 2>&1 || { tail -n 35 /tmp/ptp-shairport-build.log >&2; exit 1; }; "
        receiver_steps+="python3 /inputs/probe_nqptp.py >/tmp/nqptp-abi.json; python3 /inputs/probe_shairport.py >/tmp/shairport-abi.json; "
    if alsa:
        receiver_steps+="sh /inputs/build_alsa_pcm.sh >/tmp/ptp-alsa-build.log 2>&1 || { cat /tmp/ptp-alsa-build.log >&2; exit 1; }; "
    else:
        receiver_steps+="arm-linux-gnueabihf-gcc -std=c11 -Wall -Wextra -Werror -O2 -o /adapters/pcm-fixture /inputs/fixture.c; "
    receiver_steps+="/opt/sender/bin/python /inputs/probe_media.py; test ! -e /dev/shm/nqptp-native-media; echo smi_cleaned_up"
    if use_legacy:
        receiver_steps+="; cat /tmp/nqptp-abi.json /tmp/shairport-abi.json"
    flags=["-e","NATIVE_NQPTP_GLIBC227=1","-e","NATIVE_SHAIRPORT_GLIBC227=1"] if use_legacy else []
    if scheduled:
        flags += ["-e","NATIVE_SCHEDULED_OUTPUT=1"]
    if priming:
        flags += ["-e","NATIVE_STARTUP_SILENCE=1"]
    if alsa:
        flags += ["-e","NATIVE_ALSA_FILE=1"]
    for name, address in receivers.items():
        selection=["-e","NATIVE_PTP_GROUP=1"] if group else []
        if name != receiver:
            selection+=["-e","NATIVE_PTP_SECONDARY=1"]
        docker("run","-d","--name",name,*common,"--ip",address,
               "--tmpfs","/tmp:rw,exec,nosuid,size=384m,uid=101,gid=102",
               "--tmpfs","/run:rw,noexec,nosuid,size=8m,uid=101,gid=102",
               "--tmpfs","/adapters:rw,exec,nosuid,size=4m,uid=101,gid=102",
               "-e","NATIVE_AP2_PTP=1",*flags,*selection,"--entrypoint","/bin/sh",image,"-ec",receiver_steps)
        created.append(("container",name))
    deadline=time.monotonic()+(265 if use_legacy else 52)
    pending=set(receivers)
    while pending:
        for name in tuple(pending):
            if not status(name)["Running"] or time.monotonic()>deadline:
                raise RuntimeError("receiver failed before the ready marker")
            probe=subprocess.run(["docker","exec",name,"test","-f","/tmp/sps-native/ready.json"],
                                 capture_output=True,timeout=8)
            if probe.returncode==0:
                pending.remove(name)
        if pending:
            time.sleep(.7)
    sender_script="/inputs/send_ptp_group.py" if group else "/inputs/send_ptp.py"
    docker("run","-d","--name",sender,*common,"--ip","192.0.2.3",
           "--tmpfs","/tmp:rw,noexec,nosuid,size=16m,uid=101,gid=102",
           "--entrypoint","python3",image,sender_script)
    created.append(("container",sender))
    joined=json.loads(docker("network","inspect",network))[0]["Containers"]
    expected={**receivers,sender:"192.0.2.3"}
    assert {v["Name"]:v["IPv4Address"] for v in joined.values()}=={name:addr+"/29" for name,addr in expected.items()}
    result["network"]["expected_endpoint_count"]=len(expected)
    if not group:
        result["network"]["only_two_expected_endpoints"]=True
    deadline=time.monotonic()+18
    while time.monotonic()<deadline and status(sender)["Running"]:
        clocks=[]
        for name, address in receivers.items():
            suffix="-"+address[-1] if group else ""
            timeline=docker("exec",sender,"cat","/tmp/sender-timeline"+suffix,check=False)
            clock=docker("exec",name,"cat","/tmp/sps-native/ptp-ready",check=False)
            if re.fullmatch("[0-9a-f]{16}",timeline) and timeline==clock:
                clocks.append(clock)
        if len(clocks)==len(receivers) and len(set(clocks))==1:
            if group:
                instant=time.time_ns()//1_000_000+1500
                docker("exec",sender,"sh","-c",'printf "%s %s\\n" "$1" "$2" > /tmp/group-start',
                       "sh",clocks[0],str(instant))
                result["group_start_ms"]=instant
            else:
                docker("exec",sender,"sh","-c",'printf "%s\\n" "$1" > /tmp/receiver-clock-ready',"sh",clocks[0])
            result["clock_relay_matched"]=True
            break
        time.sleep(.4)
    for name in (sender,*receivers):
        docker("wait",name,timeout=75)
    if not result.get("clock_relay_matched") or any(status(name)["ExitCode"] for name in (sender,*receivers)):
        raise RuntimeError("PTP media verification failed")
finally:
    for kind,name in reversed(created):
        if kind=="container":
            r=subprocess.run(["docker","logs",name],capture_output=True,timeout=15)
            role="sender" if name==sender else ("receiver" if name==receiver else "receiver_peer")
            (stage/(role+".log")).write_bytes(r.stdout+r.stderr)
            result[role+"_exit"]=status(name)["ExitCode"]
            docker("rm","-f",name)
        else:
            docker("network","rm",name)
    result["cleanup"]={
        "sender_absent":not docker("ps","-aq","--filter",f"name=^{sender}$"),
        "receiver_absent":not docker("ps","-aq","--filter",f"name=^{receiver}$"),
        "network_absent":not docker("network","ls","-q","--filter",f"name=^{network}$"),
    }
    if group:
        result["cleanup"]["receiver_peer_absent"]=not docker("ps","-aq","--filter",f"name=^{receiver}-peer$")
    (stage/"remote.json").write_text(json.dumps(result,indent=2))
    print(json.dumps(result),flush=True)
