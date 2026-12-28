package relay

import (
	"crypto/x509"

	"github.com/loorisr/smtp-relay/internal/smtptest"
)

func x509Pool(up *smtptest.Server) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(up.Cert)
	return pool
}
