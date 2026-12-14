package domain

import "time"

const OIDCLoginLifetime = 10 * time.Minute

type OIDCLoginCorrelation struct {
	StateDigest    [32]byte
	BrowserDigest  [32]byte
	RegistrationID string
	CallbackURI    string
	Revision       [32]byte
}

type OIDCLoginSecrets struct {
	Nonce    string
	Verifier string
}
