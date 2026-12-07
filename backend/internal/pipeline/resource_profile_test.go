package pipeline

import "testing"

func TestResourceProfileSelection(t *testing.T) {
	const base = "version: 1\npipeline:\n  name: sample\nsteps:\n  - name: compile\n    run: make\n"
	for _, value := range []string{"null", "", `""`, "{}", "42", "Bad", "-bad", "cpu/machine"} {
		if _, err := LoadAndResolve([]byte(base + "    resource_profile: " + value + "\n")); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	for _, value := range []string{"", "compute-large"} {
		data := base
		if value != "" {
			data += "    resource_profile: " + value + "\n"
		}
		resolved, err := LoadAndResolve([]byte(data))
		if err != nil || resolved.Steps[0].ResourceProfile != value {
			t.Fatalf("profile %q: %v", value, err)
		}
	}
}
