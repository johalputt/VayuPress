// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestTier2FirewallReappliesWhenScriptChanges pins the gap that left a real
// install running the old firewall after a helper upgrade: the table already
// existed, so reconcile_tier2 never noticed that the installed firewall script
// had changed. The kernel limits were updated in the release, yet an operator
// had to toggle Tier 2 or run the script by hand before a beginner's update
// would take effect.
func TestTier2FirewallReappliesWhenScriptChanges(t *testing.T) {
	for _, cmd := range []string{"bash", "sha256sum"} {
		if _, err := exec.LookPath(cmd); err != nil {
			t.Skipf("%s not available: %v", cmd, err)
		}
	}
	dir := t.TempDir()
	control := filepath.Join(dir, "control")
	lib := filepath.Join(dir, "lib")
	bin := filepath.Join(dir, "bin")
	for _, d := range []string{control, lib, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	calls := filepath.Join(dir, "calls.txt")
	fw := filepath.Join(lib, "vayushield-firewall.sh")
	fwBody := "#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> \"$CALLS\"\nexit 0\n"
	if err := os.WriteFile(fw, []byte(fwBody), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(control, "tier2.want"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// An existing Tier 2 table: the old reconcile returned active and did nothing.
	if err := os.WriteFile(filepath.Join(bin, "nft"), []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	agentSrc, err := os.ReadFile("../../deploy/vayushield-agent.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(agentSrc)
	cut := strings.Index(src, "\ncase \"${1:-run}\" in")
	if cut < 0 {
		t.Fatal("agent main-loop dispatch is gone")
	}
	defs := filepath.Join(dir, "agent-functions.sh")
	if err := os.WriteFile(defs, []byte(src[:cut]), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func() {
		t.Helper()
		cmd := exec.Command("bash", "-c", `source "$AGENT_FUNCTIONS"; reconcile_tier2`)
		cmd.Env = append(os.Environ(),
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"VAYUSHIELD_CONTROL_DIR="+control,
			"VAYUSHIELD_LIB_DIR="+lib,
			"AGENT_FUNCTIONS="+defs,
			"CALLS="+calls,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("reconcile_tier2 failed: %v\n%s", err, out)
		}
	}
	applied := func() int {
		b, _ := os.ReadFile(calls)
		return strings.Count(string(b), "apply\n")
	}

	run()
	if got := applied(); got != 1 {
		t.Fatalf("a helper script with no recorded digest was not reapplied (apply count %d, want 1)", got)
	}
	run()
	if got := applied(); got != 1 {
		t.Fatalf("unchanged script was reapplied on the next poll (apply count %d, want 1)", got)
	}

	// A helper upgrade replaces the firewall script while the table remains
	// active. The changed digest must trigger one re-apply.
	if err := os.WriteFile(fw, []byte(fwBody+"# updated firewall\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run()
	if got := applied(); got != 2 {
		t.Fatalf("changed firewall script was not reapplied (apply count %d, want 2)", got)
	}
	run()
	if got := applied(); got != 2 {
		t.Fatalf("the new digest was not recorded (apply count %d, want 2)", got)
	}
}
