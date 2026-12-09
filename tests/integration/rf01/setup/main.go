// Command setup generates ephemeral isolated test PKI (CA, broker cert, cloud-api cert,
// EDGE-SYN-001..005 certs, EDGE-REVOKED-001 cert + X.509 CRL, rogue-CA cert, and exact ACLv2)
// into a caller-specified temporary directory outside the repository.
// Never generates production certificates.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	contract "github.com/guolichen007/crane-operations-platform/contracts/go"
	"github.com/guolichen007/crane-operations-platform/internal/fleet"
)

func main() {
	outDir := flag.String("out", "", "temporary output directory (outside repo)")
	flag.Parse()
	if *outDir == "" {
		fmt.Fprintln(os.Stderr, "--out required")
		os.Exit(2)
	}
	certsDir := filepath.Join(*outDir, "certs")
	aclDir := filepath.Join(*outDir, "acl")
	rogueDir := filepath.Join(*outDir, "rogue")
	for _, d := range []string{
		certsDir,
		filepath.Join(certsDir, "cloud"),
		filepath.Join(certsDir, "devices"),
		aclDir,
		rogueDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			panic(err)
		}
	}

	now := time.Now().UTC()
	caKey, caCert, caPEM := makeCA("RF01-Isolated-Test-CA", now)
	writePEM(filepath.Join(certsDir, "ca.crt"), caPEM)
	writePEM(filepath.Join(certsDir, "ca.pem"), caPEM) // copy for platform.TLS expectations if needed

	// Server cert with localhost + 127.0.0.1 SAN
	srvKey, srvCert, srvPEM, srvKeyPEM := makeLeaf(caCert, caKey, "mosquitto", true, big.NewInt(10), now)
	_ = srvKey
	_ = srvCert
	writePEM(filepath.Join(certsDir, "mosquitto.crt"), srvPEM)
	writePEM(filepath.Join(certsDir, "mosquitto.key"), srvKeyPEM)

	// cloud-api cert (directly in certsDir for platform.TLS(certDir, "cloud-api"))
	_, _, cloudPEM, cloudKeyPEM := makeLeaf(caCert, caKey, "cloud-api", false, big.NewInt(20), now)
	writePEM(filepath.Join(certsDir, "cloud-api.crt"), cloudPEM)
	writePEM(filepath.Join(certsDir, "cloud-api.key"), cloudKeyPEM)

	// 5 synthetic REAL Edge certs + 1 revoked cert (directly in certsDir for platform.TLS)
	devices := []contract.RuntimeDescriptor{}
	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("EDGE-SYN-%03d", i)
		asset := fmt.Sprintf("ASSET-SYN-%03d", i)
		_, _, pemC, pemK := makeLeaf(caCert, caKey, id, false, big.NewInt(int64(100+i)), now)
		writePEM(filepath.Join(certsDir, id+".crt"), pemC)
		writePEM(filepath.Join(certsDir, id+".key"), pemK)
		devices = append(devices, contract.RuntimeDescriptor{
			RuntimeDeviceId: id, ProjectId: "P-SYN", SourceMode: "REAL", AssetDeviceId: &asset,
		})
	}
	revokedSerial := big.NewInt(999)
	_, _, revC, revK := makeLeaf(caCert, caKey, "EDGE-REVOKED-001", false, revokedSerial, now)
	writePEM(filepath.Join(certsDir, "EDGE-REVOKED-001.crt"), revC)
	writePEM(filepath.Join(certsDir, "EDGE-REVOKED-001.key"), revK)

	// X.509 CRL revoking EDGE-REVOKED-001 (serial 999)
	crlDER, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: now.Add(-time.Minute),
		NextUpdate: now.Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{
			{SerialNumber: revokedSerial, RevocationTime: now.Add(-30 * time.Second)},
		},
	}, caCert, caKey)
	if err != nil {
		panic(err)
	}
	writePEM(filepath.Join(certsDir, "crl.pem"), pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: crlDER}))

	// Rogue CA + client cert (wrong CA negative test)
	rogueCAKey, rogueCACert, rogueCAPEM := makeCA("RF01-Rogue-CA", now)
	writePEM(filepath.Join(rogueDir, "ca.crt"), rogueCAPEM)
	_, _, rogueC, rogueK := makeLeaf(rogueCACert, rogueCAKey, "EDGE-SYN-001", false, big.NewInt(500), now)
	writePEM(filepath.Join(rogueDir, "EDGE-SYN-001.crt"), rogueC)
	writePEM(filepath.Join(rogueDir, "EDGE-SYN-001.key"), rogueK)

	// Exact V2 ACL
	manifest := contract.FleetManifest{TenantId: "tenant-syn", Devices: devices}
	aclText, err := fleet.ACLv2(manifest)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(aclDir, "mosquitto.acl"), []byte(aclText), 0o644); err != nil {
		panic(err)
	}
}

func makeCA(cn string, now time.Time) (*ecdsa.PrivateKey, *x509.Certificate, []byte) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	return key, cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func makeLeaf(ca *x509.Certificate, caKey *ecdsa.PrivateKey, cn string, isServer bool, serial *big.Int, now time.Time) (*ecdsa.PrivateKey, *x509.Certificate, []byte, []byte) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if isServer {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.DNSNames = []string{"localhost", "mosquitto"}
		tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		panic(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		panic(err)
	}
	return key, cert,
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func writePEM(path string, data []byte) {
	if err := os.WriteFile(path, data, 0o644); err != nil {
		panic(err)
	}
}
