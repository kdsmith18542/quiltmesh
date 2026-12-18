#!/usr/bin/env bash
# Builds qm-lab:local from the local ubuntu:24.04 image plus the host's own
# tc/ip/nft binaries and their libraries (host glibc 2.39 == image glibc).
# Nothing is downloaded.
set -eu
HERE=$(cd "$(dirname "$0")/.." && pwd); C=$HERE/work/img; rm -rf $C; mkdir -p $C/bin $C/lib
mkdir -p $C/tclib; cp /usr/lib/x86_64-linux-gnu/tc/*.dist $C/tclib/
for b in /usr/sbin/tc /usr/bin/ip /usr/sbin/nft; do
  cp -L $b $C/bin/
  ldd $b | awk '/=>/{print $3}' | while read l; do cp -Ln "$l" $C/lib/ 2>/dev/null || true; done
done
cp $HERE/target/release/qm-s1 $C/bin/
cat > $C/Dockerfile <<'DF'
FROM ubuntu:24.04
COPY lib/ /opt/hostlib/
COPY bin/ /usr/local/bin/
COPY tclib/ /usr/lib/x86_64-linux-gnu/tc/
ENV LD_LIBRARY_PATH=/opt/hostlib TC_LIB_DIR=/usr/lib/x86_64-linux-gnu/tc
DF
docker build -q -t qm-lab:local $C
