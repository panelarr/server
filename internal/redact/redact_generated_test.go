// SPDX-License-Identifier: GPL-3.0-or-later

package redact

import (
	"strings"
	"testing"
)

// Lines generated from the parts a secret is written with: whatever stands
// around it, the secret must not show.
func TestCleanGenerated(t *testing.T) {
	t.Parallel()
	const mark = "Zq9Xv7"
	befores := []string{
		"", "x ", "data_dir: /data/\\n", "path=/%0A", "Referer: /\n", "%0A", `\n`,
		"credentials: a ", "credentials=a ", `\npass:`, "%0Apwd%3A,",
	}
	names := []string{"password", "private_key", "access_key", "passphrase", "x-auth-key", "token", "pwd", "pass", "credentials", "cookies"}
	separators := []string{":", ": ", "%3A", "%253A"}
	// Each pair stands before and after the secret.
	quotes := [][2]string{{"", ""}, {`"`, `"`}, {"'", "'"}, {`\"`, `\"`}, {`\"ab\"`, ""}, {`\"\"`, ""}}
	afters := []string{"", " refused", " x"}
	lines := 0
	for _, before := range befores {
		for _, name := range names {
			for _, sep := range separators {
				for _, q := range quotes {
					for _, after := range afters {
						line := before + name + sep + q[0] + mark + q[1] + after
						lines++
						if got := Clean(line); strings.Contains(got, mark) {
							t.Fatalf("Clean(%q) = %q shows the secret", line, got)
						}
					}
				}
			}
		}
	}
	for _, line := range []string{
		"cookies: refused sid=" + mark, "cookies: open sid=" + mark + "; b=c", mark + "%0acookie%3A@D",
		`"cookie":\n \n` + mark,
	} {
		if got := Clean(line); strings.Contains(got, mark) {
			t.Errorf("Clean(%q) = %q shows the secret", line, got)
		}
	}
	t.Log(lines, "lines")
}
