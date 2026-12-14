package domain

import "regexp"

var oidcRegistrationIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func ValidOIDCRegistrationID(id string) bool { return oidcRegistrationIDPattern.MatchString(id) }

type OIDCAuthority struct {
	RegistrationID string
	Tenant         string
}

type OIDCRegistrationPin struct {
	OIDCAuthority
	Issuer          string
	HostedDomain    string
	DirectoryTenant string
}

type OIDCApprovalMethod string

const (
	OIDCVerifiedEmail OIDCApprovalMethod = "verified_email"
	OIDCExactSubject  OIDCApprovalMethod = "exact_subject"
)

type OIDCApproval struct {
	OIDCAuthority
	Method  OIDCApprovalMethod
	Issuer  string
	Subject string
}

type OIDCAdmission struct {
	OIDCAuthority
	TenantVerified bool
	EmailVerified  bool
}

func (approval OIDCApproval) Matches(admission OIDCAdmission, issuer, subject, email, provisioningEmail string) bool {
	if !admission.TenantVerified || approval.OIDCAuthority != admission.OIDCAuthority {
		return false
	}
	switch approval.Method {
	case OIDCExactSubject:
		return approval.Issuer == issuer && approval.Subject == subject
	case OIDCVerifiedEmail:
		return admission.EmailVerified && email != "" && email == provisioningEmail
	default:
		return false
	}
}
