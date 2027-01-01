# Install on a RHEL VM

Tagged releases include self-contained Linux binaries for `amd64` (x86_64) and
`arm64` (aarch64). They are built with CGO disabled, so they need no Go runtime,
C compiler, or shared SQLite library on the VM.

Set `VERSION` to a published release tag, then download and verify the matching
archive:

```bash
VERSION=v1.2.3
case "$(uname -m)" in
  x86_64) ARCH=amd64 ;;
  aarch64) ARCH=arm64 ;;
  *) echo "Unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac
ASSET="roindex_${VERSION}_linux_${ARCH}.tar.gz"
BASE_URL="https://github.com/cyno-benzene/roindex/releases/download/${VERSION}"

curl -fSLO "${BASE_URL}/${ASSET}"
curl -fSLO "${BASE_URL}/SHA256SUMS"
grep -F "  ${ASSET}" SHA256SUMS | sha256sum --check
tar -xzf "$ASSET"
```

Install the binary and configure the service account. Edit the copied config
to set the VM's roots and mount checks before enabling the service:

```bash
sudo install -m 0755 roindex /usr/local/bin/roindex
sudo useradd --system --user-group --home-dir /var/lib/roindex \
  --shell /sbin/nologin roindex
sudo install -d -o roindex -g roindex -m 0700 /var/lib/roindex
sudo install -d -o root -g roindex -m 0750 /etc/roindex
sudo install -o root -g roindex -m 0640 config.example.yaml /etc/roindex/config.yaml
sudo install -m 0644 roindex.service /etc/systemd/system/roindex.service
sudoedit /etc/roindex/config.yaml
sudo -u roindex /usr/local/bin/roindex --config /etc/roindex/config.yaml config check
sudo systemctl daemon-reload
sudo systemctl enable --now roindex
```

The service runs as the unprivileged `roindex` user and stores its default
SQLite database in `/var/lib/roindex`. Ensure that user can read every
configured root and that network mounts are available before the service
starts. Check service output with `sudo journalctl -u roindex`.
