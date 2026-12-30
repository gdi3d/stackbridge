package check

import (
	"testing"

	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

func TestTmpfsExceptionIsExactAndScoped(t *testing.T) {
	const approved = "/tmp:rw,nosuid,nodev,mode=1777"
	project := config.Project{Allow: config.Allow{Tmpfs: map[string][]string{"app": {approved, "/tmp:rw,nodev,mode=1777"}}}}
	for _, test := range []struct {
		name, service, mount string
		allows, canReview    bool
	}{
		{"approved", "app", approved, true, false},
		{"other service", "worker", approved, false, true},
		{"different mode", "app", "/tmp:rw,nosuid,nodev,mode=700", false, true},
		{"missing nosuid even with an entry", "app", "/tmp:rw,nodev,mode=1777", false, false},
		{"conflicting options", "app", "/tmp:rw,ro,nosuid,nodev", false, false},
		{"unsafe mode", "app", "/tmp:rw,nosuid,nodev,mode=4777", false, false},
		{"root mount", "app", "/:rw,nosuid,nodev", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			validator := Validator{Project: project, exceptions: make(map[protocol.Refusal]Exception)}
			validator.tmpfs(test.service, []string{test.mount})
			if (len(validator.Refusals) == 0) != test.allows || (len(validator.exceptions) > 0) != test.canReview {
				t.Fatalf("refusals: %+v; reviewable: %+v", validator.Refusals, validator.exceptions)
			}
		})
	}
}
