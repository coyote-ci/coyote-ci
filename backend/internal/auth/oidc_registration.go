package auth

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/coyote-ci/coyote-ci/backend/internal/domain"
)

const defaultOIDCRegistrationID = "default"
const googleOIDCIssuer = "https://accounts.google.com"

var googleHostedDomainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
var googleWorkspaceCustomerIDPattern = regexp.MustCompile(`^C[0-9a-zA-Z]+$`)

type OIDCRegistrationConfig struct {
	ID                 string
	IssuerURL          string
	GoogleHostedDomain string
	DirectoryTenantID  string
}

type OIDCRegistration struct {
	id                 string
	issuer             string
	googleHostedDomain string
	directoryTenantID  string
}

func (r OIDCRegistration) Kind() string {
	if r.issuer == githubIdentityNamespace {
		return ProviderKindGitHub
	}
	return ProviderKindOIDC
}

func NewOIDCRegistration(cfg OIDCRegistrationConfig) (OIDCRegistration, error) {
	id := cfg.ID
	if id == "" {
		id = defaultOIDCRegistrationID
	}
	if !domain.ValidOIDCRegistrationID(id) {
		return OIDCRegistration{}, errors.New("OIDC_REGISTRATION_ID must be a lowercase identifier of at most 63 characters")
	}
	issuer := strings.TrimSpace(cfg.IssuerURL)
	parsed, err := url.Parse(issuer)
	issuerURLError := errors.New("OIDC_ISSUER_URL must be an absolute HTTPS issuer URL (HTTP is allowed on localhost and loopback IPs)")
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || strings.ContainsAny(issuer, "?#") {
		return OIDCRegistration{}, issuerURLError
	}
	host := parsed.Hostname()
	loopbackHTTP := parsed.Scheme == "http" && (strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback())
	if parsed.Scheme != "https" && !loopbackHTTP {
		return OIDCRegistration{}, issuerURLError
	}
	domain := strings.ToLower(strings.TrimSpace(cfg.GoogleHostedDomain))
	if domain != "" && (issuer != googleOIDCIssuer || len(domain) > 253 || !googleHostedDomainPattern.MatchString(domain)) {
		return OIDCRegistration{}, errors.New("OIDC_GOOGLE_HOSTED_DOMAIN requires the Google issuer and an exact hosted domain")
	}
	if tenant := cfg.DirectoryTenantID; tenant != "" && (domain == "" || !googleWorkspaceCustomerIDPattern.MatchString(tenant) || cfg.ID == "") {
		return OIDCRegistration{}, errors.New("OIDC_DIRECTORY_TENANT_ID requires an explicit registration ID, Google hosted domain, and stable Workspace customer ID")
	}
	return OIDCRegistration{id: id, issuer: issuer, googleHostedDomain: domain, directoryTenantID: cfg.DirectoryTenantID}, nil
}

func (r OIDCRegistration) acceptsIssuer(issuer string) bool {
	return r.issuer != "" && (issuer == r.issuer || (r.issuer == googleOIDCIssuer && issuer == "accounts.google.com"))
}

func (r OIDCRegistration) allowsFirstBinding(issuer, hostedDomain string) bool {
	return r.acceptsIssuer(issuer) && (r.googleHostedDomain == "" || r.googleHostedDomain == hostedDomain)
}

func (r OIDCRegistration) Pin() domain.OIDCRegistrationPin {
	tenant := r.issuer
	if r.googleHostedDomain != "" {
		tenant = r.googleHostedDomain
	}
	if r.directoryTenantID != "" {
		tenant = r.directoryTenantID
	}
	return domain.OIDCRegistrationPin{OIDCAuthority: domain.OIDCAuthority{RegistrationID: r.id, Tenant: tenant},
		Issuer: r.issuer, HostedDomain: r.googleHostedDomain, DirectoryTenant: r.directoryTenantID}
}

func (r OIDCRegistration) ValidateApproval(approval domain.OIDCApproval) bool {
	if r.issuer == "" || approval.OIDCAuthority != r.Pin().OIDCAuthority {
		return false
	}
	if r.Kind() == ProviderKindGitHub {
		id, err := strconv.ParseInt(approval.Subject, 10, 64)
		return approval.Method == domain.OIDCExactSubject && approval.Issuer == githubIdentityNamespace &&
			err == nil && id > 0 && strconv.FormatInt(id, 10) == approval.Subject
	}
	switch approval.Method {
	case domain.OIDCVerifiedEmail:
		return r.issuer == googleOIDCIssuer && approval.Issuer == "" && approval.Subject == ""
	case domain.OIDCExactSubject:
		return r.acceptsIssuer(approval.Issuer) && strings.TrimSpace(approval.Subject) != "" && len(approval.Subject) <= 255 &&
			strings.IndexFunc(approval.Subject, func(char rune) bool { return char < ' ' || char > '~' }) < 0
	}
	return false
}

type OIDCBinding struct {
	Issuer  string
	Subject string
}

type DirectoryIdentity struct {
	RegistrationID string
	TenantID       string
	Subject        string
}

type VerifiedDirectoryLink struct {
	OIDC      OIDCBinding
	Directory DirectoryIdentity
}

func (r OIDCRegistration) DirectoryRegistration() (registrationID, tenantID string) {
	return r.id, r.directoryTenantID
}

func (r OIDCRegistration) DirectoryIssuers() []string {
	if r.directoryTenantID == "" {
		return nil
	}
	return []string{r.issuer, "accounts.google.com"}
}

func (r OIDCRegistration) AcceptsDirectoryBinding(binding OIDCBinding) bool {
	return r.directoryTenantID != "" && r.acceptsIssuer(binding.Issuer) && strings.TrimSpace(binding.Subject) != ""
}

func (r OIDCRegistration) AssociateDirectoryIdentity(binding OIDCBinding, verified VerifiedDirectoryLink) (DirectoryIdentity, error) {
	identity := verified.Directory
	if !r.AcceptsDirectoryBinding(binding) || binding != verified.OIDC ||
		identity.RegistrationID != r.id || identity.TenantID != r.directoryTenantID ||
		strings.TrimSpace(identity.Subject) == "" {
		return DirectoryIdentity{}, errors.New("verified directory identity does not match the OIDC binding and registration")
	}
	return identity, nil
}
