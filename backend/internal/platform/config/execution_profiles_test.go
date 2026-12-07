package config

import (
	"strings"
	"testing"
)

func TestExecutionProfiles(t *testing.T) {
	const project = "688f295a-7656-4dee-b432-11920f2698ce"
	const raw = `{"large":{"cpu_millis":4000,"memory_mib":8192,"project_ids":["` + project + `"]}}`
	profiles, err := ParseExecutionProfiles(raw)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := profiles.Resolve(project, "large")
	if err != nil || prior.CPUMillis != 4000 || profiles.AuthorizeReplay(project, prior) != nil {
		t.Fatal(prior, err)
	}
	if _, denied := profiles.Resolve("other", "large"); denied == nil {
		t.Fatal("unexpected grant")
	}
	prior.MemoryMiB++
	if profiles.AuthorizeReplay(project, prior) == nil {
		t.Fatal("memory above ceiling")
	}
	prior.MemoryMiB--
	prior.CPUMillis++
	if profiles.AuthorizeReplay(project, prior) == nil {
		t.Fatal("CPU above ceiling")
	}
	delete(profiles, "large")
	if profiles.AuthorizeReplay(project, prior) == nil {
		t.Fatal("removed profile")
	}
	for _, bad := range []string{"null", "[", raw + "{}", strings.Replace(raw, "4000", "99", 1), strings.Replace(raw, "4000", "128001", 1), strings.Replace(raw, "8192", "127", 1), strings.Replace(raw, "8192", "1048577", 1), strings.Replace(raw, "4000", "4000.5", 1), strings.Replace(raw, "4000", "9999999999999999999999", 1), strings.Replace(raw, "4000", `4000,"cpu_millis":4000`, 1), strings.Replace(raw, "large", "Bad", 1), strings.Replace(raw, project, "x", 1), strings.Replace(raw, "project_ids", "projects", 1), raw[:len(raw)-1] + "," + raw[1:]} {
		if _, parseErr := ParseExecutionProfiles(bad); parseErr == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	for _, valid := range []string{"", "{}", strings.Replace(raw, `"`+project+`"`, "", 1)} {
		catalog, parseErr := ParseExecutionProfiles(valid)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		if _, denied := catalog.Resolve(project, "large"); denied == nil {
			t.Fatal("empty grants permit resolution")
		}
	}
}
