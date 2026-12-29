# Trusted tooling preparation only; no source checkout or credentials are sent.
# A dated official Debian snapshot pins transitive dependencies too.
FROM debian:bookworm-slim@sha256:60eac759739651111db372c07be67863818726f754804b8707c90979bda511df
RUN printf '%s\n' \
 'deb [check-valid-until=no] http://snapshot.debian.org/archive/debian/20261029T000000Z bookworm main' \
 'deb [check-valid-until=no] http://snapshot.debian.org/archive/debian-security/20261029T000000Z bookworm-security main' \
 > /etc/apt/sources.list && rm /etc/apt/sources.list.d/debian.sources \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
 qemu-utils=1:7.2+dfsg-7+deb12u18+b3 e2fsprogs=1.47.0-2+b2 \
 util-linux=2.38.1-5+deb12u3 fdisk=2.38.1-5+deb12u3 gdisk=1.0.9-2.1 python3=3.11.2-1+b1 \
 && rm -rf /var/lib/apt/lists/*
ENTRYPOINT ["/bin/sh"]
