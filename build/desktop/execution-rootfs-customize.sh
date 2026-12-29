#!/bin/sh
# Trusted, offline customization. No chroot, loop devices, host /dev or mounts.
# --check-inputs runs on the host. --build runs in the pinned userspace builder.
set -eu
exec python3 - "$@" <<'PY'
import hashlib, json, os, pathlib, re, subprocess, sys, tarfile

mode, input_dir = sys.argv[1:3]
inputs = pathlib.Path(input_dir)
def fail(message):
    raise SystemExit(message)
def run(*args):
    return subprocess.check_output(args, stderr=subprocess.STDOUT, text=True)
def debug(command): return run('debugfs','-R',command,str(root))
def listing(path):
    text = debug('ls -p ' + path)
    entries=[]
    for line in text.splitlines():
        fields=line.split('/')
        if len(fields)>5 and fields[1].isdigit() and fields[5] not in ('.','..'):
            entries.append((fields[5],int(fields[2],8)))
    return entries
def verify_root():
    if not re.search(r'(?m)^Inode:.*Type:\s+directory\b', debug('stat /work')):
        fail('canonical /work must be a real directory')
    for path in ['/root/.ssh','/home','/etc/ssh','/var/lib/cloud','/etc/netplan','/etc/network','/etc/systemd/network','/etc/NetworkManager/system-connections','/var/lib/systemd','/var/lib/urandom','/var/log']:
        if listing(path): fail('non-pristine image directory '+path)
    sizes = re.findall(r'(?m)^User:.*\bSize:\s*(\d+)\s*$', debug('stat /etc/machine-id'))
    if sizes != ['0']: fail('persisted machine identity')
    print('verified pristine filesystem')
def verify_guest_service():
    service = debug('cat /etc/systemd/system/apvmguest@.service')
    if not re.search(r'(?m)^ExecStart=/usr/local/bin/apvmguest --root=/work(?:\s|$)', service):
        fail('guest service must use canonical /work root')
if mode == '--verify-service':
    root = pathlib.Path(input_dir)
    verify_guest_service()
    sys.exit(0)
if mode == '--verify-root':
    root = pathlib.Path(input_dir)
    verify_root()
    sys.exit(0)
lock = json.loads((inputs / 'lock.json').read_text())
def digest(path):
    h = hashlib.sha256()
    with open(path, 'rb') as f:
        for block in iter(lambda: f.read(4 << 20), b''): h.update(block)
    return h.hexdigest()
def check():
    for a in lock['artifacts']:
        name, sha = a['name'], a['sha256']
        if not re.fullmatch(r'[a-zA-Z0-9_.-]+', name) or not re.fullmatch(r'[0-9a-f]{64}', sha):
            fail('invalid offline input declaration')
        p = inputs / name
        if not p.is_file() or p.is_symlink(): fail('missing offline input %s sha256:%s' % (name, sha))
        if digest(p) != sha: fail('offline input digest mismatch %s sha256:%s' % (name, sha))
    for image in lock.get('images', []):
        with tarfile.open(inputs / image['archive']) as archive:
            # Read bounded metadata only; never unpack an upstream archive on host.
            def metadata(name):
                member = archive.getmember(name)
                if not member.isfile() or member.size > (1 << 20): fail('invalid image metadata')
                return archive.extractfile(member).read(1 << 20)
            manifests = json.loads(metadata('manifest.json'))
            if len(manifests) != 1: fail('expected one declared offline image')
            config = metadata(manifests[0]['Config'])
            if 'sha256:' + hashlib.sha256(config).hexdigest() != image['imageID']: fail('offline image config identity mismatch ' + image['reference'])
            c = json.loads(config)
            if c['architecture'] != 'arm64' or c['os'] != 'linux': fail('missing ARM64 offline image ' + image['reference'])
check()
if mode == '--check-inputs':
    print('verified all declared offline inputs')
    sys.exit(0)
if mode != '--build': fail('unknown build operation')
out = pathlib.Path(sys.argv[3])
if any(out.iterdir()): fail('output directory must be fresh and empty')
raw, root = out / 'execution.raw', out / 'root.ext4'
run('qemu-img', 'convert', '-f', 'qcow2', '-O', 'raw', str(inputs / 'base.qcow2'), str(raw))
# Resolve the Linux root partition from its type, never a hard-coded byte offset.
table = json.loads(run('sfdisk','--json',str(raw)))['partitiontable']
parts = [p for p in table['partitions'] if p['type'].lower() == '0fc63daf-8483-4772-8e79-3d69d8477de4']
if len(parts) != 1 or table['sectorsize'] != 512: fail('unsupported base partition layout')
part = parts[0]; offset, size = part['start'] * 512, part['size'] * 512
with open(raw,'rb') as src, open(root,'wb') as dst:
    src.seek(offset)
    remaining = size
    while remaining:
        block = src.read(min(4 << 20,remaining))
        if not block: fail('truncated root partition')
        dst.write(block); remaining -= len(block)
# Extend the LAST root partition, leaving ESP/BIOS partitions untouched.
if any(p['start'] > part['start'] for p in table['partitions']): fail('root must be last partition')
disk_bytes = lock['profile']['diskBytes']
root_bytes = disk_bytes - offset - (1 << 20)
with open(root,'r+b') as f: f.truncate(root_bytes)
result = subprocess.run(['e2fsck','-fy',str(root)],stdout=subprocess.PIPE,stderr=subprocess.STDOUT,text=True)
if result.returncode not in (0,1): fail(result.stdout)
run('resize2fs',str(root))
commands = []
def remove_tree(path):
    for name, modebits in listing(path):
        child = path + '/' + name
        if modebits & 0o170000 == 0o040000: remove_tree(child); commands.append('rmdir '+child)
        else: commands.append('rm '+child)
def mkdir(path): commands.append('mkdir '+path)
def write(source,target,executable=False):
    commands.extend(['rm '+target,'write '+str(source)+' '+target])
    if executable: commands.append('set_inode_field '+target+' mode 0100755')
def generated(name,content,target,executable=False):
    source=out/name; source.write_text(content); write(source,target,executable)

# Pristine upstream only: no previous cluster, user, key, cloud-init, or net state.
for path in ['/root/.ssh','/home','/etc/ssh','/var/lib/cloud','/etc/netplan','/etc/network','/etc/systemd/network','/etc/NetworkManager/system-connections','/var/lib/systemd','/var/lib/dhcp','/var/lib/urandom','/var/log']:
    remove_tree(path)
for path in ['/etc/machine-id','/var/lib/dbus/machine-id','/etc/hostname','/etc/resolv.conf']:
    commands.append('rm '+path)
write('/dev/null','/etc/machine-id')
write('/dev/null','/etc/resolv.conf')
for name in ['cloud-init.service','cloud-init-local.service','cloud-config.service','cloud-final.service','systemd-networkd.service','systemd-networkd.socket','systemd-networkd-wait-online.service','ssh.service','ssh.socket','apt-daily.timer','apt-daily-upgrade.timer','systemd-timesyncd.service']:
    commands.extend(['rm /etc/systemd/system/'+name,'symlink /etc/systemd/system/'+name+' /dev/null'])
mkdir('/work'); mkdir('/opt/oap'); mkdir('/opt/oap/offline')
write(inputs/'apvmguest','/usr/local/bin/apvmguest',True)
write(inputs/'kind','/usr/local/bin/kind',True)
write(inputs/'kubectl','/usr/local/bin/kubectl',True)
# Docker static archive is official, checksum-verified, and extracted only here,
# inside the bounded, networkless preparation container.
with tarfile.open(inputs/'docker.tgz') as archive:
    for member in archive:
        if member.isfile():
            if not re.fullmatch(r'docker/[a-zA-Z0-9_.-]+',member.name): fail('unexpected Docker archive path')
            target=out/pathlib.Path(member.name).name
            with archive.extractfile(member) as src, open(target,'wb') as dst:
                while block:=src.read(4 << 20): dst.write(block)
            write(target,'/usr/local/bin/'+target.name,True)
for name in ['node.tar','workload.tar','lock.json']:
    write(inputs/name,'/opt/oap/offline/'+name)
write(inputs/'apvmguest.service','/etc/systemd/system/apvmguest@.service')
write(inputs/'execution-startup-diagnostics.sh','/usr/local/bin/apvm-startup-diagnostics',True)
generated('apvm-startup-diagnostics.service','''[Unit]
Description=Bounded passive invocation startup evidence
[Service]
Type=exec
ExecStart=/bin/sh /usr/local/bin/apvm-startup-diagnostics
RuntimeMaxSec=90
TimeoutStopSec=1
Restart=no
StandardInput=null
StandardOutput=tty
StandardError=null
TTYPath=/dev/hvc0
[Install]
WantedBy=multi-user.target
''','/etc/systemd/system/apvm-startup-diagnostics.service')
commands.append('symlink /etc/systemd/system/multi-user.target.wants/apvm-startup-diagnostics.service /etc/systemd/system/apvm-startup-diagnostics.service')
generated('apvmguest.socket','[Unit]\nDescription=Invocation vsock\n[Socket]\nListenStream=vsock::5052\nAccept=yes\n[Install]\nWantedBy=sockets.target\n','/etc/systemd/system/apvmguest.socket')
commands.append('symlink /etc/systemd/system/sockets.target.wants/apvmguest.socket /etc/systemd/system/apvmguest.socket')
generated('docker.service','''[Unit]
Description=Offline invocation Docker engine
[Service]
Type=notify
ExecStart=/usr/local/bin/dockerd --host=unix:///run/docker.sock --storage-driver=overlay2 --ip6tables=false
Restart=on-failure
[Install]
WantedBy=multi-user.target
''','/etc/systemd/system/docker.service')
# No NIC exists at the hypervisor. Internal Docker bridge networking is needed
# by kind and intentionally allowed within this invocation only.
generated('ap-offline-import.service','''[Unit]
Description=Verify and import declared offline images
Requires=docker.service
After=docker.service
[Service]
Type=oneshot
ExecStart=/usr/local/bin/ap-offline import
RemainAfterExit=yes
''','/etc/systemd/system/ap-offline-import.service')
# This script never pulls. Validate local content identities before kind can run.
images=lock['images']
guest='''#!/bin/sh
set -eu
cd /opt/oap/offline
'''
for image in images:
    guest+='''if [ "${1:-check}" = import ]; then
  echo '%s  %s' | sha256sum -c -
  docker load -i '%s'
  docker image inspect '%s' >/dev/null
  docker tag '%s' '%s'
fi
if [ "$(docker image inspect --format '{{.Id}}' '%s' 2>/dev/null || true)" != '%s' ]; then
  echo 'missing offline image %s' >&2
  exit 1
fi
''' % (next(a['sha256'] for a in lock['artifacts'] if a['name']==image['archive']),image['archive'],image['archive'],image['imageID'],image['imageID'],image['alias'],image['alias'],image['imageID'],image['reference'])
node=next(i for i in images if i['role']=='node'); workload=next(i for i in images if i['role']=='workload')
guest+='''case "${1:-check}" in
import|check) ;;
kind)
  export KUBECONFIG=/work/kubeconfig
  kind create cluster --name offline --image '%s' --wait 120s
  kind load docker-image --name offline '%s'
  kubectl run synthetic --image='%s' --image-pull-policy=Never --restart=Never --command -- sh -c 'printf "offline synthetic workload\\n"; sleep 3600'
  kubectl wait --for=condition=Ready pod/synthetic --timeout=120s
  ;;
*) echo 'expected import, check, or kind' >&2; exit 2 ;;
esac
''' % (node['alias'],workload['alias'],workload['alias'])
generated('ap-offline',guest,'/usr/local/bin/ap-offline',True)
# Prevent cloud-init from synthesizing networking on first boot.
commands.append('write /dev/null /etc/cloud/cloud-init.disabled')
command_file=out/'debugfs.commands'; command_file.write_text('\n'.join(commands)+'\n')
log=run('debugfs','-w','-f',str(command_file),str(root)); (out/'customize.log').write_text(log)
# Verify actual filesystem state, not claims in the manifest.
verify_root()
verify_guest_service()
for name in ['node.tar','workload.tar']:
    if 'File not found' in debug('stat /opt/oap/offline/'+name): fail('missing baked offline image '+name)
result=subprocess.run(['e2fsck','-fy',str(root)],stdout=subprocess.PIPE,stderr=subprocess.STDOUT,text=True)
if result.returncode not in (0,1): fail(result.stdout)
# Enlarge GPT and rewrite only the last root partition size without mounts.
run('qemu-img','resize','-f','raw',str(raw),str(disk_bytes))
run('sgdisk','-e',str(raw))
partition_number=table['partitions'].index(part)+1
run('sgdisk','-d',str(partition_number),'-n',f'{partition_number}:{part["start"]}:{part["start"]+root_bytes//512-1}','-t',f'{partition_number}:8300',str(raw))
with open(root,'rb') as src, open(raw,'r+b') as dst:
    dst.seek(offset)
    while block:=src.read(4 << 20): dst.write(block)
manifest={'schema':1,'platform':'linux/arm64','sha256':digest(raw),'diskBytes':disk_bytes,'lockSHA256':digest(inputs/'lock.json'),'agentSHA256':digest(inputs/'apvmguest'),'serviceSHA256':digest(inputs/'apvmguest.service'),'startupDiagnosticsSHA256':digest(inputs/'execution-startup-diagnostics.sh'),'profile':lock['profile'],'inputs':lock['artifacts'],'builder':json.loads((inputs/'builder.json').read_text()),'recipeSHA256':digest(inputs/'customize.sh'),'offlineImages':images,'verified':{'canonicalWorkRoot':True,'emptyMachineID':True,'noSSHKeys':True,'noRandomSeed':True,'noExternalNetworkConfiguration':True,'noCloudState':True},'format':'raw','coldBootOnly':True}
(out/'execution.manifest.json').write_text(json.dumps(manifest,indent=2)+'\n')
os.chmod(raw,0o400)
print(json.dumps(manifest,indent=2))
PY
