package deployer

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"skiff/pkg/store"
)

func TestAutoRollbackEnabled(t *testing.T) {
	if !autoRollbackEnabled(store.ProjectConfig{}) {
		t.Fatal("expected nil AutoRollback to default to true")
	}
	on := true
	if !autoRollbackEnabled(store.ProjectConfig{AutoRollback: &on}) {
		t.Fatal("expected explicit true AutoRollback to return true")
	}
	off := false
	if autoRollbackEnabled(store.ProjectConfig{AutoRollback: &off}) {
		t.Fatal("expected explicit false AutoRollback to return false")
	}
}

func TestSafeReleaseIDAndGenerateReleaseID(t *testing.T) {
	if got := safeReleaseID("20261230_105000_abcd\n"); got != "20261230_105000_abcd" {
		t.Fatalf("unexpected cleaned id: %q", got)
	}
	for _, bad := range []string{"", ".", "..", "../etc", "a/b", "bad;rm -rf /", "has space"} {
		if got := safeReleaseID(bad); got != "" {
			t.Fatalf("expected %q to be rejected, got %q", bad, got)
		}
	}

	id1 := generateReleaseID()
	id2 := generateReleaseID()
	if safeReleaseID(id1) == "" || safeReleaseID(id2) == "" {
		t.Fatalf("generated unsafe release ids: %q, %q", id1, id2)
	}
	if id1 == id2 {
		t.Fatalf("expected back-to-back release ids to differ, both were %q", id1)
	}
}

func TestBuildActivationScriptFailsFast(t *testing.T) {
	proj := store.ProjectConfig{
		SharedFiles:    []string{".env", "uploads"},
		RestartCommand: "sudo systemctl restart myapp && sudo systemctl reload caddy",
	}
	script, autoLinked := buildActivationScript(proj, "/opt/skiff/apps/myapp", "/opt/skiff/apps/myapp/shared", "/opt/skiff/apps/myapp/releases/r1")
	if autoLinked {
		t.Fatal("expected autoLinked=false when .env is already in SharedFiles")
	}
	if strings.Contains(script, "|| true") && strings.Index(script, "systemctl restart") < strings.LastIndex(script, "|| true") {
		t.Fatalf("trailing || true could swallow restart failure: %s", script)
	}
	if !strings.Contains(script, "&& ( sudo systemctl restart myapp && sudo systemctl reload caddy )") {
		t.Fatalf("expected restartCommand chained with && in subshell, got: %s", script)
	}
}

func TestBuildRollbackCommand(t *testing.T) {
	cmd := buildRollbackCommand("/opt/skiff/apps/myapp", "r1", "systemctl restart myapp")
	if !strings.Contains(cmd, "[ -d '/opt/skiff/apps/myapp/releases/r1' ]") {
		t.Fatalf("expected directory existence check, got: %s", cmd)
	}
	if !strings.Contains(cmd, "ln -sfn '/opt/skiff/apps/myapp/releases/r1' '/opt/skiff/apps/myapp/current'") {
		t.Fatalf("expected symlink switch, got: %s", cmd)
	}
	if !strings.Contains(cmd, "&& ( systemctl restart myapp )") {
		t.Fatalf("expected restart command chained with &&, got: %s", cmd)
	}
}

func TestBuildPruneScriptProtectsActiveAndPrev(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	appDir := t.TempDir()
	releasesDir := filepath.Join(appDir, "releases")
	names := []string{"r1", "r2", "r3", "r4"}
	base := time.Now().Add(-10 * time.Minute)
	for i, n := range names {
		p := filepath.Join(releasesDir, n)
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
		ts := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate having rolled back to the oldest release (r1) while keeping 2.
	// r4 and r3 are newest, r1 is active (must NEVER be deleted), r2 should be pruned.
	if err := os.Symlink(filepath.Join(releasesDir, "r1"), filepath.Join(appDir, "current")); err != nil {
		t.Fatal(err)
	}

	script := buildPruneScript(appDir, "r2", 2)
	// With keep=2, r4 and r3 fill keep slots, wait: prevRelease=r2 is protected
	// when keep>=2, so let's pass prevRelease="r3" to verify r2 gets pruned while r1 & r3 stay.
	script = buildPruneScript(appDir, "r3", 2)
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("prune script failed: %v (%s)", err, string(out))
	}

	for _, mustExist := range []string{"r1", "r3", "r4"} {
		if _, err := os.Stat(filepath.Join(releasesDir, mustExist)); err != nil {
			t.Fatalf("expected %s to be kept, got err: %v", mustExist, err)
		}
	}
	if _, err := os.Stat(filepath.Join(releasesDir, "r2")); !os.IsNotExist(err) {
		t.Fatalf("expected r2 to be pruned, stat err: %v", err)
	}
}

func TestPipelineDeployLockAndCancel(t *testing.T) {
	p := NewPipeline(nil, nil)

	ctxA, err := p.Begin("proj-a")
	if err != nil {
		t.Fatalf("unexpected error starting proj-a: %v", err)
	}
	if _, err := p.Begin("proj-a"); err == nil {
		t.Fatal("expected concurrent deploy for proj-a to be rejected")
	}
	if _, err := p.Begin("proj-b"); err != nil {
		t.Fatalf("expected deploy for different project proj-b to succeed: %v", err)
	}

	if !p.Cancel("proj-a") {
		t.Fatal("expected Cancel(proj-a) to return true")
	}
	if ctxA.Err() == nil {
		t.Fatal("expected proj-a context to be cancelled")
	}
	if p.Cancel("missing") {
		t.Fatal("expected Cancel(missing) to return false")
	}

	p.End("proj-a")
	p.End("proj-b")

	if _, err := p.Begin("proj-a"); err != nil {
		t.Fatalf("expected proj-a to be deployable again after End: %v", err)
	}
	p.End("proj-a")
}
