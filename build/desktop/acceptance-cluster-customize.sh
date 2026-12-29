#!/bin/sh
# Acceptance-only trusted control cluster. Userspace debugfs; no mount/chroot/dev.
# Its NAT/SSH/share belong to the control cluster, never an experiment VM.
set -eu
exec python3 - "$@" <<'PY'
import hashlib,json,os,pathlib,re,subprocess,sys
mode,location=sys.argv[1:3]
inputs=pathlib.Path(location)
def fail(message): raise SystemExit(message)
def run(*args): return subprocess.check_output(args,stderr=subprocess.STDOUT,text=True)
def digest(path):
    h=hashlib.sha256()
    with open(path,'rb') as f:
        for block in iter(lambda:f.read(4<<20),b''): h.update(block)
    return h.hexdigest()
if not (inputs/'inputs.json').is_file(): fail('missing trusted control input manifest')
pins=json.loads((inputs/'inputs.json').read_text())
for name,want in pins.items():
    path=inputs/name
    if not re.fullmatch(r'[a-zA-Z0-9_.-]+',name) or not re.fullmatch(r'[a-f0-9]{64}',want): fail('invalid control input pin')
    if not path.is_file() or path.is_symlink() or digest(path)!=want: fail('unverified trusted control input '+name)
required=['base.qcow2','k3s','k3s-airgap-images-arm64.tar.zst','apguest','apvmrelay','images-minimal.tar','authorized_keys','k3s.service','apguest.service','apvmrelay.service','ssh-hostkeys.service','ssh-service-hostkeys.conf','10-ap-dhcp.network','wait-online-timeout.conf','k3s-config.yaml','sshd-ap.conf']
if any(name not in pins for name in required): fail('missing declared control input')
if mode=='--check-inputs':
    print('verified trusted control inputs');sys.exit(0)
if mode!='--build': fail('unknown control image operation')
out=pathlib.Path(sys.argv[3])
if any(out.iterdir()): fail('control output directory must be fresh')
raw,root=out/'rootfs.img',out/'root.ext4'
run('qemu-img','convert','-f','qcow2','-O','raw',str(inputs/'base.qcow2'),str(raw))
table=json.loads(run('sfdisk','--json',str(raw)))['partitiontable']
parts=[p for p in table['partitions'] if p['type'].lower()=='0fc63daf-8483-4772-8e79-3d69d8477de4']
if len(parts)!=1 or table['sectorsize']!=512: fail('unsupported control base layout')
part=parts[0];offset,size=part['start']*512,part['size']*512
if any(p['start']>part['start'] for p in table['partitions']): fail('root must be last partition')
with open(raw,'rb') as src,open(root,'wb') as dst:
    src.seek(offset)
    while size:
        block=src.read(min(4<<20,size))
        if not block: fail('truncated root partition')
        dst.write(block);size-=len(block)
disk_bytes=20<<30;root_bytes=disk_bytes-offset-(1<<20)
with open(root,'r+b') as f:f.truncate(root_bytes)
def fsck():
    result=subprocess.run(['e2fsck','-fy',str(root)],stdout=subprocess.PIPE,stderr=subprocess.STDOUT,text=True)
    if result.returncode not in (0,1):fail(result.stdout)
fsck();run('resize2fs',str(root))
def debug(command):return run('debugfs','-R',command,str(root))
def listing(path):
    entries=[]
    for line in debug('ls -p '+path).splitlines():
        fields=line.split('/')
        if len(fields)>5 and fields[1].isdigit() and fields[5] not in ('.','..'):entries.append((fields[5],int(fields[2],8)))
    return entries
commands=[]
def remove_tree(path):
    for name,bits in listing(path):
        child=path+'/'+name
        if bits&0o170000==0o040000:remove_tree(child);commands.append('rmdir '+child)
        else:commands.append('rm '+child)
def write(source,target,mode=0o100644):
    commands.extend(['rm '+target,'write '+str(source)+' '+target,'set_inode_field '+target+' mode 0'+format(mode,'o')])
for path in ['/root/.ssh','/home','/var/lib/cloud','/etc/netplan','/etc/network','/etc/systemd/network','/var/lib/systemd','/var/lib/dhcp','/var/log']:
    remove_tree(path)
for name,_ in listing('/etc/ssh'):
    if name.startswith('ssh_host_'):commands.append('rm /etc/ssh/'+name)
for path in ['/etc/machine-id','/var/lib/dbus/machine-id','/etc/hostname']:
    commands.append('rm '+path)
empty=out/'empty';empty.write_bytes(b'')
write(empty,'/etc/machine-id');write(empty,'/etc/cloud/cloud-init.disabled')
for unit in ['cloud-init.service','cloud-init-local.service','cloud-config.service','cloud-final.service','apt-daily.timer','apt-daily-upgrade.timer']:
    commands.extend(['rm /etc/systemd/system/'+unit,'symlink /etc/systemd/system/'+unit+' /dev/null'])
for path in ['/etc/rancher','/etc/rancher/k3s','/var/lib/rancher','/var/lib/rancher/k3s','/var/lib/rancher/k3s/agent','/var/lib/rancher/k3s/agent/images','/var/lib/ap','/root/.ssh','/etc/ssh/sshd_config.d','/etc/systemd/system/ssh.service.d','/etc/systemd/network','/etc/systemd/system/systemd-networkd-wait-online.service.d']:
    commands.append('mkdir '+path)
for name in ['k3s','apguest','apvmrelay']:write(inputs/name,'/usr/local/bin/'+name,0o100755)
write(inputs/'acceptance-diagnostics.sh','/usr/local/bin/acceptance-diagnostics',0o100755)
for name in ['acceptance-diagnostics.service','k3s.service','apguest.service','apvmrelay.service','ssh-hostkeys.service']:write(inputs/name,'/etc/systemd/system/'+name)
for name,target in {
 'ssh-service-hostkeys.conf':'/etc/systemd/system/ssh.service.d/10-ap-hostkeys.conf',
 '10-ap-dhcp.network':'/etc/systemd/network/10-ap-dhcp.network',
 'wait-online-timeout.conf':'/etc/systemd/system/systemd-networkd-wait-online.service.d/10-ap-timeout.conf',
 'k3s-config.yaml':'/etc/rancher/k3s/config.yaml',
 'sshd-ap.conf':'/etc/ssh/sshd_config.d/10-ap.conf',
 'k3s-airgap-images-arm64.tar.zst':'/var/lib/rancher/k3s/agent/images/k3s-airgap-images-arm64.tar.zst',
 'images-minimal.tar':'/var/lib/rancher/k3s/agent/images/images-minimal.tar',
}.items():write(inputs/name,target)
write(inputs/'authorized_keys','/root/.ssh/authorized_keys',0o100600)
commands.append('set_inode_field /root/.ssh mode 040700')
for unit in ['acceptance-diagnostics','k3s','apguest','ssh-hostkeys']:
    commands.extend(['rm /etc/systemd/system/multi-user.target.wants/'+unit+'.service','symlink /etc/systemd/system/multi-user.target.wants/'+unit+'.service /etc/systemd/system/'+unit+'.service'])
commands.extend(['rm /etc/systemd/system/multi-user.target.wants/ssh.service','symlink /etc/systemd/system/multi-user.target.wants/ssh.service /lib/systemd/system/ssh.service'])
# Relay stays disabled until the real Desktop opt-in starts it.
fstab=out/'fstab';fstab.write_text(subprocess.check_output(['debugfs','-R','cat /etc/fstab',str(root)],stderr=subprocess.DEVNULL,text=True)+'\napmem /var/lib/ap virtiofs defaults 0 0\n');write(fstab,'/etc/fstab')
script=out/'debugfs.commands';script.write_text('\n'.join(commands)+'\n')
(out/'customize.log').write_text(run('debugfs','-w','-f',str(script),str(root)))
# Inspect the actual filesystem before publishing; never treat source intent as proof.
for name,target in [('authorized_keys','/root/.ssh/authorized_keys'),('apvmrelay.service','/etc/systemd/system/apvmrelay.service'),('10-ap-dhcp.network','/etc/systemd/network/10-ap-dhcp.network')]:
    if (inputs/name).read_text().strip() not in debug('cat '+target):fail('missing control payload '+name)
if 'File not found' not in debug('stat /etc/systemd/system/multi-user.target.wants/apvmrelay.service'):fail('relay must start disabled')
for path in ['/usr/local/bin/k3s','/usr/local/bin/apguest','/usr/local/bin/apvmrelay','/var/lib/rancher/k3s/agent/images/images-minimal.tar']:
    if 'File not found' in debug('stat '+path):fail('missing baked control payload '+path)
fsck();run('qemu-img','resize','-f','raw',str(raw),str(disk_bytes));run('sgdisk','-e',str(raw))
number=table['partitions'].index(part)+1
run('sgdisk','-d',str(number),'-n',f'{number}:{part["start"]}:{part["start"]+root_bytes//512-1}','-t',f'{number}:8300',str(raw))
with open(root,'rb') as src,open(raw,'r+b') as dst:
    dst.seek(offset)
    while block:=src.read(4<<20):dst.write(block)
manifest={'schema':1,'purpose':'isolated-native-acceptance-control-cluster','sha256':digest(raw),'diskBytes':disk_bytes,'inputs':pins,'relayInitiallyDisabled':True}
(out/'cluster.manifest.json').write_text(json.dumps(manifest,indent=2)+'\n')
os.chmod(raw,0o400)
print('verified private control cluster image '+manifest['sha256'])
PY
