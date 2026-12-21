package device

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

const (
	certLife  = 365 * 24 * time.Hour
	certRenew = 30 * 24 * time.Hour
)

// Cert is serve's TLS certificate and its SHA-256 fingerprint.
type Cert struct {
	TLS         tls.Certificate
	Fingerprint string
	// Made is true when this call generated it.
	Made bool
}

// LoadCert returns the home's self-signed certificate for hosts, IPs or DNS names, which it
// always covers with 127.0.0.1, ::1 and localhost. It reuses tls/cert.pem and tls/key.pem when
// they hold a valid pair that covers every host and is good for 30 more days, and otherwise
// writes a new ECDSA P-256 pair, valid for a year, in their place.
func LoadCert(h store.Home, hosts []string, now time.Time) (Cert, error) {
	hosts = append(slices.Clone(hosts), "127.0.0.1", "::1", "localhost")
	slices.Sort(hosts)
	hosts = slices.Compact(hosts)
	dir := h.TLS()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Cert{}, err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return Cert{}, err
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return Cert{}, fmt.Errorf("%s must be a private dir (mode 700), not a link; run chmod 700 on it", dir)
	}
	lock, err := store.LockDir(dir)
	if err != nil {
		return Cert{}, err
	}
	defer lock.Unlock()
	if c, err := readCert(h, hosts, now); err == nil {
		return c, nil
	}
	certPEM, keyPEM, err := newCert(hosts, now)
	if err != nil {
		return Cert{}, err
	}
	// The key goes first: a crash between the writes leaves a pair that does not match, which
	// the next start replaces.
	if err := store.WriteFile(h.TLS("key.pem"), keyPEM, 0o600); err != nil {
		return Cert{}, err
	}
	if err := store.WriteFile(h.TLS("cert.pem"), certPEM, 0o600); err != nil {
		return Cert{}, err
	}
	c, err := readCert(h, hosts, now)
	c.Made = true
	return c, err
}

func readCert(h store.Home, hosts []string, now time.Time) (Cert, error) {
	certPEM, err := store.ReadNoFollow(h.TLS("cert.pem"), 64<<10)
	if err != nil {
		return Cert{}, err
	}
	kf, err := store.OpenNoFollow(h.TLS("key.pem"))
	if err != nil {
		return Cert{}, err
	}
	defer kf.Close()
	fi, err := kf.Stat()
	if err != nil {
		return Cert{}, err
	}
	if !fi.Mode().IsRegular() {
		return Cert{}, errors.New("the key is not a regular file")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return Cert{}, errors.New("the key is readable by others")
	}
	const maxKey = 64 << 10
	keyPEM, err := io.ReadAll(io.LimitReader(kf, maxKey+1))
	if err != nil {
		return Cert{}, err
	}
	if len(keyPEM) > maxKey {
		return Cert{}, errors.New("the key file is too large")
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return Cert{}, err
	}
	leaf := pair.Leaf
	if now.Before(leaf.NotBefore) || leaf.NotAfter.Sub(now) < certRenew {
		return Cert{}, errors.New("the certificate is not valid for 30 more days")
	}
	for _, host := range hosts {
		if leaf.VerifyHostname(host) != nil {
			return Cert{}, fmt.Errorf("the certificate does not cover %s", host)
		}
	}
	return Cert{TLS: pair, Fingerprint: Fingerprint(leaf.Raw)}, nil
}

func newCert(hosts []string, now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "munsu serve"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certLife),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), nil
}

// Fingerprint is the SHA-256 of a certificate's DER as colon-separated hex pairs.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	h := strings.ToUpper(hex.EncodeToString(sum[:]))
	pairs := make([]string, 0, len(sum))
	for i := 0; i < len(h); i += 2 {
		pairs = append(pairs, h[i:i+2])
	}
	return strings.Join(pairs, ":")
}

// LANHost is the IPv4 address to advertise: a private (RFC 1918) address of an interface that
// is up and not loopback, else any such interface's IPv4.
func LANHost() (string, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	var private, other []string
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipn.IP.To4()
			switch {
			case ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast():
			case ip.IsPrivate():
				private = append(private, ip.String())
			default:
				other = append(other, ip.String())
			}
		}
	}
	if all := append(private, other...); len(all) > 0 {
		return all[0], nil
	}
	return "", errors.New("no network interface that is up has an IPv4 address other than loopback")
}
