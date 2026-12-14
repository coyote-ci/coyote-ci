package auth

import (
	"encoding/json"
	"testing"
)

func TestIdentityFromOIDCClaimsAllowsOptionalEmail(t *testing.T) {
	var claims oidcClaims
	if err := json.Unmarshal([]byte(`{"email":false,"email_verified":"true","preferred_username":"coyote-user"}`), &claims); err != nil {
		t.Fatal(err)
	}
	identity := identityFromOIDCClaims(claims)
	if identity.Email != "" || identity.DisplayName == nil || *identity.DisplayName != "coyote-user" {
		t.Fatalf("unexpected identity: %+v", identity)
	}
}

func stringPointer(value string) *string {
	return &value
}

func equalStringPointers(left *string, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}
