package auth

import "testing"

func TestOIDCRegistrationAdmission(t *testing.T) {
	registration, err := NewOIDCRegistration(OIDCRegistrationConfig{ID: "workspace", IssuerURL: googleOIDCIssuer, GoogleHostedDomain: "Example.COM"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		issuer string
		domain string
		allow  bool
	}{
		{googleOIDCIssuer, "example.com", true},
		{"accounts.google.com", "example.com", true},
		{googleOIDCIssuer, "", false},
		{googleOIDCIssuer, "other.example.com", false},
		{"https://other.example.com", "example.com", false},
	} {
		if allowed := registration.allowsFirstBinding(test.issuer, test.domain); allowed != test.allow {
			t.Errorf("allow first binding for %q / %q = %t; want %t", test.issuer, test.domain, allowed, test.allow)
		}
	}
}

func TestOIDCRegistrationConfig(t *testing.T) {
	for _, cfg := range []OIDCRegistrationConfig{
		{ID: "not a slug", IssuerURL: googleOIDCIssuer},
		{IssuerURL: "http://issuer.example.com"},
		{IssuerURL: "http://localhost.example.com"},
		{IssuerURL: "http://192.168.1.10"},
		{IssuerURL: "https://user@issuer.example.com"},
		{IssuerURL: "https://issuer.example.com?tenant=example"},
		{IssuerURL: "https://issuer.example.com", GoogleHostedDomain: "example.com"},
		{IssuerURL: googleOIDCIssuer, GoogleHostedDomain: "*.example.com"},
		{IssuerURL: googleOIDCIssuer, GoogleHostedDomain: "example.com", DirectoryTenantID: "C0123abc"},
		{ID: "workspace", IssuerURL: googleOIDCIssuer, DirectoryTenantID: "C0123abc"},
		{ID: "workspace", IssuerURL: googleOIDCIssuer, GoogleHostedDomain: "example.com", DirectoryTenantID: "my_customer"},
	} {
		if _, err := NewOIDCRegistration(cfg); err == nil {
			t.Errorf("accepted invalid registration %+v", cfg)
		}
	}
	registration, err := NewOIDCRegistration(OIDCRegistrationConfig{IssuerURL: googleOIDCIssuer})
	if err != nil || registration.id != "default" || !registration.allowsFirstBinding(googleOIDCIssuer, "") {
		t.Fatalf("default Google registration = %+v, %v", registration, err)
	}
}

func TestOIDCRegistrationLocalDiscoveryIssuers(t *testing.T) {
	for _, issuer := range []string{"http://localhost:5556/dex", "http://127.0.0.1:5556/dex", "http://[::1]:5556/dex"} {
		registration, err := NewOIDCRegistration(OIDCRegistrationConfig{IssuerURL: issuer})
		if err != nil || !registration.acceptsIssuer(issuer) {
			t.Errorf("local issuer %q was not accepted verbatim: %+v, %v", issuer, registration, err)
		}
	}
}

func TestOIDCRegistrationDirectoryAssociation(t *testing.T) {
	registration, err := NewOIDCRegistration(OIDCRegistrationConfig{
		ID: "workspace", IssuerURL: googleOIDCIssuer, GoogleHostedDomain: "example.com", DirectoryTenantID: "C0123abc",
	})
	if err != nil {
		t.Fatal(err)
	}
	binding := OIDCBinding{Issuer: "accounts.google.com", Subject: "oidc-subject"}
	directory := DirectoryIdentity{RegistrationID: "workspace", TenantID: "C0123abc", Subject: "directory-user-id"}
	link := VerifiedDirectoryLink{OIDC: binding, Directory: directory}
	if actual, matchErr := registration.AssociateDirectoryIdentity(binding, link); matchErr != nil || actual != directory {
		t.Fatalf("association = %+v, %v", actual, matchErr)
	}
	for _, change := range []func(*VerifiedDirectoryLink){
		func(evidence *VerifiedDirectoryLink) { evidence.OIDC.Issuer = googleOIDCIssuer },
		func(evidence *VerifiedDirectoryLink) { evidence.OIDC.Subject = "different-subject" },
		func(evidence *VerifiedDirectoryLink) { evidence.Directory.RegistrationID = "other-provider" },
		func(evidence *VerifiedDirectoryLink) { evidence.Directory.TenantID = "Cother" },
		func(evidence *VerifiedDirectoryLink) { evidence.Directory.Subject = "" },
	} {
		mismatch := link
		change(&mismatch)
		if _, matchErr := registration.AssociateDirectoryIdentity(binding, mismatch); matchErr == nil {
			t.Error("accepted mismatched association evidence")
		}
	}
	registration.directoryTenantID = ""
	if _, matchErr := registration.AssociateDirectoryIdentity(binding, link); matchErr == nil {
		t.Error("accepted association without a configured directory tenant")
	}
}
