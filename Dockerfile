# syntax=docker/dockerfile:1.6

FROM fedora:44 AS build
RUN dnf install -y golang libnbd-devel
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -o /migratekit main.go

FROM fedora:44 AS runtime
ARG VIRTIO_WIN_PACKAGE=virtio-win
ARG VIRTIO_WIN_PACKAGE_SHA256=
ADD https://fedorapeople.org/groups/virt/virtio-win/virtio-win.repo /etc/yum.repos.d/virtio-win.repo
# The SMBus catalog is signed with a development certificate that Windows does
# not trust. Its deterministic installation failure makes virt-v2v 2.12 retry
# firstboot indefinitely. Keep the remaining drivers and certificate checks.
RUN \
  virtio_pkg="$VIRTIO_WIN_PACKAGE" && \
  if [ -n "$VIRTIO_WIN_PACKAGE_SHA256" ]; then \
    curl -fsSL "$VIRTIO_WIN_PACKAGE" -o /tmp/virtio-win.rpm && \
    printf '%s  %s\n' "$VIRTIO_WIN_PACKAGE_SHA256" /tmp/virtio-win.rpm | sha256sum -c - && \
    virtio_pkg=/tmp/virtio-win.rpm; \
  fi && \
  dnf install --refresh -y nbdkit nbdkit-vddk-plugin libnbd virt-v2v "$virtio_pkg" && \
  rm -f /tmp/virtio-win.rpm && \
  find /usr/share/virtio-win -iname 'smbus.*' -delete && \
  dnf clean all && \
  rm -rf /var/cache/dnf
# Prefer the curated unpacked tree over the package's unmodified driver ISO.
ENV VIRTIO_WIN=/usr/share/virtio-win
COPY --from=build /migratekit /usr/local/bin/migratekit
ENTRYPOINT ["/usr/local/bin/migratekit"]

FROM fedora:44 AS openvddk-download
# The upstream release is Linux x86-64 only. Verify both the release archive
# and its file manifest, and retain the license, notices and SBOM with it.
ADD --checksum=sha256:69d835a52dd88ac89e5ab55140476e3f4b6b74292eb7a589cbe3214445aae59e \
    https://github.com/openvddk/openvddk/releases/download/v0.7.5/openvddk-runtime-0.7.5-d7262efa169c.tar.gz /tmp/openvddk.tar.gz
RUN test "$(uname -m)" = x86_64 && \
    mkdir -p /opt/openvddk && \
    tar -xzf /tmp/openvddk.tar.gz --strip-components=1 -C /opt/openvddk && \
    cd /opt/openvddk && sha256sum -c SHA256SUMS && \
    test "$(readlink lib64)" = lib

FROM runtime AS openvddk
COPY --from=openvddk-download /opt/openvddk/ /usr/lib64/vmware-vix-disklib/
RUN nbdkit vddk --dump-plugin > /tmp/openvddk-plugin && \
    grep -Fx 'vddk_library_version=8' /tmp/openvddk-plugin && \
    rm /tmp/openvddk-plugin
