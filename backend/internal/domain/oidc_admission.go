package domain

import (
	"regexp"
	"strconv"
	"strings"
)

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

func (pin OIDCRegistrationPin) AcceptsExactSubject(issuer, subject string) bool {
	if pin.Issuer == "" || (pin.Issuer != issuer && (pin.Issuer != "https://accounts.google.com" || issuer != "accounts.google.com")) {
		return false
	}
	if pin.Issuer == "urn:coyote:identity:github.com" {
		id, err := strconv.ParseInt(subject, 10, 64)
		return err == nil && id > 0 && strconv.FormatInt(id, 10) == subject
	}
	return strings.TrimSpace(subject) != "" && len(subject) <= 255 &&
		strings.IndexFunc(subject, func(char rune) bool { return char < ' ' || char > '~' }) < 0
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
