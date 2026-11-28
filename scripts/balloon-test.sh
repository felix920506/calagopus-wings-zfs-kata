#!/bin/sh
# Allocate and free 1.5 GiB inside a Kata VM and watch the VM's host RSS.
# Without reclaim_guest_freed_memory the RSS stays at its peak; with it, it drops
# back within ~20 s. Run as root on the host.
docker run -d --runtime kata --memory 3g --name balloon-test busybox:1.37 \
  sh -c 'sleep 8; dd if=/dev/zero of=/dev/null bs=1500M count=1 2>/dev/null; sleep 60' >/dev/null
trap 'docker rm -f balloon-test >/dev/null' EXIT
PID=$(docker inspect -f '{{.State.Pid}}' balloon-test)
rss(){ ps -o rss= -p "$PID" | awk '{printf "%d MiB", $1/1024}'; }
echo "qemu balloon: $(tr '\0' ' ' < /proc/$PID/cmdline | grep -o 'virtio-balloon[^ ]*' || echo none)"
echo "t=0s   idle:              $(rss)"
sleep 10; echo "t=10s  after alloc+free:  $(rss)"
sleep 10; echo "t=20s                     $(rss)"
sleep 15; echo "t=35s                     $(rss)"
