package domain

import "time"

const ServiceAccountCredentialPrefix = "coyote_sa_"

type ServiceAccountCredential struct {
	ID, ServiceAccountID, Name, DisplayPrefix, IssuedByPrincipalID string
	Scopes                                                         []APITokenScope
	CreatedAt, ExpiresAt                                           time.Time
	LastUsedAt, RevokedAt                                          *time.Time
}

func ValidServiceAccountCredentialScopes(scopes []APITokenScope) bool {
	switch len(scopes) {
	case 1:
		return scopes[0] == APITokenScopeArtifactRead || scopes[0] == APITokenScopeBuildRead
	case 2:
		return scopes[0] == APITokenScopeArtifactRead && scopes[1] == APITokenScopeBuildRead
	default:
		return false
	}
}
