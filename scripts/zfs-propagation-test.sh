#!/bin/sh
# Check that a dataset created and mounted *inside* the Wings container is visible
# on the host and to a fresh container (what game servers get). Run as root on the host.
set -eu
POOL=${POOL:-tank}
W=${WINGS_CONTAINER:-calagopus-wings-wings-1}
VOL=${VOLUMES:-/var/lib/calagopus-wings/volumes}
T=$POOL/zz-propagation-test
docker exec "$W" sh -c "zfs create -o mountpoint=$VOL/zz-propagation-test -o refquota=1G $T && echo hello > $VOL/zz-propagation-test/f && zfs snapshot $T@t1"
trap 'docker exec "$W" zfs destroy -r "$T"' EXIT
echo "host sees mount:   $(grep -c zz-propagation-test /proc/self/mounts)"
echo "host reads file:   $(cat $VOL/zz-propagation-test/f)"
echo "container reads:   $(docker run --rm --runtime runc -v $VOL/zz-propagation-test:/d busybox:1.37 cat /d/f)"
zfs list -t all -r -o name,refquota "$T"
