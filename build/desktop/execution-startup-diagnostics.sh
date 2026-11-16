#!/bin/sh
# Passive fixed-enum boot evidence only. The systemd RuntimeMaxSec bounds all
# queries/sleeps; Restart=no and this per-boot guard prevent repeated streams.
set -u
mkdir /run/apvm-startup-diagnostics 2>/dev/null || exit 0
# Only a validated integer leaves this bounded fixed-file read. Nine seconds
# digits keep all millisecond arithmetic exact and well below shell overflow.
clock_millis() {
  head -c 129 /proc/uptime 2>/dev/null | awk '
    NR==1 && length($0)<=128 && NF==2 {
      if ($1 ~ /^(0|[1-9][0-9]*)([.][0-9]+)?$/ && $2 ~ /^[0-9]+([.][0-9]+)?$/) {
        split($1,part,".")
        if(length(part[1])<=9) value=part[1]*1000+substr(part[2] "000",1,3)
      }
    }
    END {if(NR==1 && value!="") printf "%.0f\n",value; else print "-1"}'
}
progress() {
  now=$(clock_millis)
  elapsed=-1
  if [ "$clock_start" -ge 0 ] && [ "$now" -ge "$clock_last" ]; then
    clock_last=$now
    delta=$((now-clock_start))
    [ "$delta" -gt 120000 ] || elapsed=$delta
  fi
  printf 'APVMPROGRESS 1 %s %d %d %s\n' "$1" "$round" "$elapsed" "$2"
}
finish() {
  # EXIT runs once for normal/error/signal exits. A hard kill or blocked output
  # may omit this best-effort record; it never proves actor termination.
  trap - 0
  [ "$round" -lt 10 ] || round=9
  progress end "$terminal_status"
}
round=0
clock_start=$(clock_millis)
clock_last=$clock_start
terminal_status=error
trap finish 0
trap 'terminal_status=terminated; exit 143' TERM
trap 'terminal_status=terminated; exit 130' INT
progress start running
sample() {
  # Bound both time and captured output. Never emit unit IDs or stderr.
  if state=$(timeout --kill-after=0.1 1 /bin/bash -o pipefail -c '
    systemctl show "$1" --no-pager -p LoadState -p ActiveState -p SubState -p Result -p ExecMainStatus 2>/dev/null | head -c 4097
  ' sh "$2" 2>/dev/null); then
    [ "${#state}" -lt 4096 ] || state=
  else
    state=
  fi
  printf '%s\n' "$state" | awk -v round="$round" -v unit="$1" '
    BEGIN {load="";active="unknown";substate="unknown";result="unknown";status=-1;count=0}
    /^LoadState=/ {count++;load=substr($0,11)}
    /^ActiveState=/ {v=substr($0,13);if(v ~ /^(active|inactive|activating|deactivating|failed|reloading)$/) active=v}
    /^SubState=/ {v=substr($0,10);if(v ~ /^(dead|running|exited|failed|start|start-pre|start-post|auto-restart|stop|stop-sigterm|stop-sigkill|stop-post|final-sigterm|final-sigkill)$/) substate=v}
    /^Result=/ {v=substr($0,8);if(v ~ /^(success|exit-code|signal|core-dump|timeout|resources|start-limit-hit|protocol|dependency|oom-kill)$/) result=v}
    /^ExecMainStatus=/ {v=substr($0,16);if(v ~ /^[0-9]+$/ && length(v)<=3 && v+0<=255) status=v+0}
    END {
      if(count!=1 || load!="loaded") {active="unknown";substate="unknown";result="unknown";status=-1}
      printf "APVMUNIT 1 %d %s %s %s %s %d\n",round,unit,active,substate,result,status
    }'
}
while [ "$round" -lt 10 ]; do
  sample docker docker.service
  sample import ap-offline-import.service
  sample guest 'apvmguest@*.service'
  progress round running
  round=$((round+1))
  [ "$round" -ge 10 ] || sleep 6 || exit $?
done
terminal_status=complete
