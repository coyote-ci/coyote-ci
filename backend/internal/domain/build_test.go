package domain

import "testing"

func TestBuildReplaySourceMode(t *testing.T) {
	registration, connection, provider, blank := "registration", "connection", "provider", " "
	complete := Build{RegisteredRepositoryID: &registration, SCMConnectionID: &connection, ProviderRepositoryID: &provider}
	for _, test := range []struct {
		name  string
		build Build
		mode  BuildSourceMode
		want  BuildSourceMode
	}{
		{name: "legacy snapshot", want: BuildSourceRegisteredSCM, build: complete},
		{name: "new snapshot", mode: BuildSourceRegisteredSCM, want: BuildSourceRegisteredSCM, build: complete},
		{name: "URL only", mode: BuildSourceURLOnly, want: BuildSourceURLOnly},
		{name: "legacy URL is not proof", build: Build{RepoURL: &provider}},
		{name: "partial", build: Build{RegisteredRepositoryID: &registration}},
		{name: "blank tuple", build: Build{RegisteredRepositoryID: &registration, SCMConnectionID: &connection, ProviderRepositoryID: &blank}},
		{name: "registered without tuple", mode: BuildSourceRegisteredSCM},
		{name: "URL mode with tuple", mode: BuildSourceURLOnly, build: complete},
		{name: "invalid explicit mode", mode: "other", build: complete},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.build.SourceMode = test.mode
			if got := test.build.ReplaySourceMode(); got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}
