#!/bin/sh
# Show why the proxy rewrites resolv.conf: Docker's embedded DNS (127.0.0.11) is not
# reachable from a Kata VM. Then check DNS through the proxy. Run as root on the host.
NET=${NET:-calagopus_nw}
PROXY=${PROXY:-unix:///run/calagopus-docker-proxy/docker.sock}
VOL=${VOLUMES:-/var/lib/calagopus-wings/volumes}/dns-check
mkdir -p "$VOL"
for rt in runc kata; do
  echo "direct, $rt: $(docker run --rm --runtime $rt --network $NET --dns 1.1.1.1 busybox:1.37 \
    sh -c 'nslookup example.com 2>&1 | grep -E "Address|timed out" | tail -1')"
done
echo "via proxy (kata): $(docker -H $PROXY run --rm --network $NET --dns 1.1.1.1 -v $VOL:/home/container busybox:1.37 \
  sh -c 'grep -m1 nameserver /etc/resolv.conf; nslookup example.com 2>&1 | grep Address | tail -1' | tr '\n' ' ')"
rmdir "$VOL"
