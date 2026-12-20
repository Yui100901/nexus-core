package deviceidentity

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"time"
)

// The signer holds only a persistent handle, an optional authorization file
// path and a public key. The private key is never requested from the TPM.
type tpmSigner struct {
	handle   string
	authFile string
	key      *ecdsa.PublicKey
}

var persistentHandle = regexp.MustCompile("^0x81[0-9a-fA-F]{6}$")
var errTPM = errors.New("TPM signing key unavailable")

func runTPM(tool string, input []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, args...)
	// Do not pass License, session or administrator environment variables to a helper.
	cmd.Env = []string{}
	for _, name := range []string{"TPM2TOOLS_TCTI", "LD_LIBRARY_PATH"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	cmd.Dir = "/"
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		return nil, errTPM
	}
	return out, nil
}

// OpenTPM opens an existing, non-migratable P-256 signing object using Linux
// tpm2-tools. Never fall back to a software key when a handle was selected.
func OpenTPM(handle string) (crypto.Signer, error) {
	if runtime.GOOS != "linux" || !persistentHandle.MatchString(handle) {
		return nil, errTPM
	}
	var auth string
	if path, set := os.LookupEnv("NEXUS_TPM_AUTH_FILE"); set {
		info, err := os.Lstat(path)
		if err != nil || !filepath.IsAbs(path) || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() == 0 {
			return nil, errTPM
		}
		auth = path
	}
	read := func(format string) ([]byte, error) {
		return runTPM("tpm2_readpublic", nil, "-Q", "-c", handle, "-f", format, "-o", "/dev/stdout")
	}
	// TPMT_PUBLIC begins with type, nameAlg and TPMA_OBJECT in network order.
	raw, err := read("tpmt")
	if err != nil || len(raw) < 8 {
		return nil, errTPM
	}
	const fixedTPM, fixedParent, sensitiveDataOrigin, restricted, decrypt, sign = 1 << 1, 1 << 4, 1 << 5, 1 << 16, 1 << 17, 1 << 18
	const required = fixedTPM | fixedParent | sensitiveDataOrigin | sign
	flags := binary.BigEndian.Uint32(raw[4:8])
	if flags&required != required || flags&(restricted|decrypt) != 0 {
		return nil, errTPM
	}
	der, err := read("der")
	if err != nil {
		return nil, err
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	k, ok := pub.(*ecdsa.PublicKey)
	if err != nil || !ok || k.Curve != elliptic.P256() {
		return nil, errTPM
	}
	return &tpmSigner{handle: handle, authFile: auth, key: k}, nil
}

func (s *tpmSigner) Public() crypto.PublicKey { return s.key }

func (s *tpmSigner) Sign(_ io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts == nil || opts.HashFunc() != crypto.SHA256 || len(digest) != crypto.SHA256.Size() {
		return nil, errTPM
	}
	args := []string{"-Q", "-c", s.handle, "-g", "sha256", "-s", "ecdsa", "-d", "-f", "plain", "-o", "/dev/stdout"}
	if s.authFile != "" {
		args = append(args, "-p", "file:"+s.authFile)
	}
	sig, err := runTPM("tpm2_sign", digest, args...)
	if err != nil || !ecdsa.VerifyASN1(s.key, digest, sig) {
		return nil, errTPM
	}
	return sig, nil
}
