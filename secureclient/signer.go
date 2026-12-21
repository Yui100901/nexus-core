package secureclient

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"nexus-core/deviceidentity"
)

// The sample assumes a trusted parent directory. On Windows protect it via ACL.
func privatePath(path string, directory bool) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if (directory && !fi.IsDir()) || (!directory && !fi.Mode().IsRegular()) ||
		(runtime.GOOS != "windows" && fi.Mode().Perm()&0077 != 0) {
		return errors.New("expected a private directory (0700) or regular file (0600)")
	}
	return nil
}

// A hardware implementation can return a non-exportable P-256 crypto.Signer.
func deviceSigner(dir string, create bool) (crypto.Signer, error) {
	if handle, set := os.LookupEnv("NEXUS_TPM_HANDLE"); set {
		return deviceidentity.OpenTPM(handle)
	}
	path := filepath.Join(dir, "device.p8")
	err := privatePath(path, false)
	if create && errors.Is(err, os.ErrNotExist) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		raw, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(raw)
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
		return key, nil
	}
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	value, err := x509.ParsePKCS8PrivateKey(raw)
	key, ok := value.(*ecdsa.PrivateKey)
	if err != nil || !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("invalid device signing key")
	}
	return key, nil
}

func attestation() (string, error) {
	path := os.Getenv("NEXUS_DEVICE_ATTESTATION_FILE")
	if path == "" {
		return "", nil
	}
	body, err := os.ReadFile(path)
	if err != nil || len(body) == 0 {
		return "", errors.New("cannot load device attestation")
	}
	return string(body), nil
}
