package toolsummary

import "testing"

func TestBashSummaryValueFlags(t *testing.T) {
	cases := []struct {
		name       string
		cmd        string
		wantTarget string
	}{
		{"grep --max-count", `grep --max-count 1 needle file.go`, "needle"},
		{"grep -m", `grep -m 3 needle file.go`, "needle"},
		{"grep --exclude-dir", `grep -rn --exclude-dir vendor needle .`, "needle"},
		{"rg -g", `rg -g '*.go' TODO`, "TODO"},
		{"rg -t", `rg -t go TODO`, "TODO"},
		{"rg --type-not", `rg --type-not js TODO`, "TODO"},
		{"python -c", `python3 -c 'import sys; print(sys.version)'`, "(inline)"},
		{"python -u -c", `python -u -c 'print(1)'`, "(inline)"},
		{"python script keeps -c arg", `python3 tool.py -c config.yaml`, "tool.py"},
		{"node -e", `node -e 'console.log(1)'`, "(inline)"},
		{"git -C", `git -C /home/me/repo status`, "status"},
		{"git -c", `git -c core.pager=cat log -5`, "log"},
		{"jj -R", `jj -R ../other log`, "log"},
		{"kubectl -n", `kubectl -n prod get pods`, "get"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, got := BashSummary(tc.cmd)
			if got != tc.wantTarget {
				t.Errorf("BashSummary(%q) target = %q, want %q", tc.cmd, got, tc.wantTarget)
			}
		})
	}
}
