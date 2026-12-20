#!/usr/bin/env bash
# Runs entirely against a new, disposable swtpm instance on loopback.
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
dir=$(mktemp -d)
port=${NEXUS_TEST_TPM_PORT:-23690}
[[ $port =~ ^[1-9][0-9]{3,4}$ && $port -lt 65535 ]] || exit 1
swtpm socket --tpm2 --tpmstate dir="$dir" --pid file="$dir/pid" \
  --server type=tcp,port="$port",bindaddr=127.0.0.1 \
  --ctrl type=tcp,port=$((port+1)),bindaddr=127.0.0.1 \
  --flags not-need-init,startup-clear &
pid=$!
cleanup() {
  kill "$pid" 2>/dev/null || true
  wait "$pid" || true
  rm -rf -- "$dir"
}
trap cleanup EXIT
for _ in {1..50}; do
  kill -0 "$pid"
  [[ -s "$dir/pid" ]] && break
  sleep 0.1
done
[[ -s "$dir/pid" && $(cat "$dir/pid") == "$pid" ]]
export TPM2TOOLS_TCTI="swtpm:host=127.0.0.1,port=$port"
export NEXUS_TPM_AUTH_FILE="$dir/auth"
export NEXUS_TPM_HANDLE=0x81010020
openssl rand 24 > "$NEXUS_TPM_AUTH_FILE"
tpm2_createprimary -T "$TPM2TOOLS_TCTI" -Q -C o -p "file:$NEXUS_TPM_AUTH_FILE" \
  -G ecc256:ecdsa-sha256 -a 'fixedtpm|fixedparent|sensitivedataorigin|userwithauth|sign' -c "$dir/device.ctx"
tpm2_evictcontrol -T "$TPM2TOOLS_TCTI" -Q -C o -c "$dir/device.ctx" "$NEXUS_TPM_HANDLE"

go run -mod=readonly ./examples/device-csr -product-id 5 -device desktop-7 > "$dir/device.csr"
openssl req -in "$dir/device.csr" -verify -noout
# Test CA for the simulator only. Never issue production credentials on this basis.
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -sha256 -days 1 \
  -subj "/CN=Temporary test device CA" -keyout "$dir/ca.key" -out "$dir/ca.pem" \
  -addext 'basicConstraints=critical,CA:TRUE,pathlen:0' -addext 'keyUsage=critical,keyCertSign'
hash=$(printf '%s' desktop-7 | sha256sum | cut -d ' ' -f 1)
cat > "$dir/device.ext" <<EXT
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=URI:urn:nexus-core:device:5:$hash
EXT
openssl x509 -req -in "$dir/device.csr" -CA "$dir/ca.pem" -CAkey "$dir/ca.key" \
  -CAcreateserial -days 1 -sha256 -extfile "$dir/device.ext" -out "$dir/device.pem"
openssl verify -purpose sslclient -CAfile "$dir/ca.pem" "$dir/device.pem"
NEXUS_TEST_TPM_HANDLE="$NEXUS_TPM_HANDLE" NEXUS_DEVICE_CA_FILE="$dir/ca.pem" \
  NEXUS_TEST_TPM_ATTESTATION="$dir/device.pem" go test -count=1 -mod=readonly -v ./deviceidentity
