package deployer

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"skiff/pkg/builder"
	"skiff/pkg/sshclient"
	"skiff/pkg/store"
)

var safeReleaseIDRegexp = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

type Pipeline struct {
	builder   *builder.Runner
	store     *store.Manager
	emitEvent func(event string, data any)
	mu        sync.Mutex
	active    map[string]context.CancelFunc
}

func NewPipeline(mgr *store.Manager, emitter func(string, any)) *Pipeline {
	return &Pipeline{
		builder:   builder.NewRunner(),
		store:     mgr,
		emitEvent: emitter,
		active:    make(map[string]context.CancelFunc),
	}
}

// Begin claims an exclusive deployment slot for projectID and returns its
// cancellable context. Returns an error if a deploy for that project is active.
func (p *Pipeline) Begin(projectID string) (context.Context, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active == nil {
		p.active = make(map[string]context.CancelFunc)
	}
	if _, exists := p.active[projectID]; exists {
		return nil, fmt.Errorf("a deployment is already running for project %q", projectID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.active[projectID] = cancel
	return ctx, nil
}

// End releases the deployment slot for projectID and cleans up its context.
func (p *Pipeline) End(projectID string) {
	p.mu.Lock()
	cancel, exists := p.active[projectID]
	if exists {
		delete(p.active, projectID)
	}
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Cancel requests cancellation of an active deployment for projectID.
func (p *Pipeline) Cancel(projectID string) bool {
	p.mu.Lock()
	cancel, exists := p.active[projectID]
	p.mu.Unlock()
	if !exists || cancel == nil {
		return false
	}
	cancel()
	return true
}

func (p *Pipeline) log(msg string) {
	if p.emitEvent != nil {
		p.emitEvent("deploy:log", msg)
	}
}

func (p *Pipeline) step(stepName string, status string) {
	if p.emitEvent != nil {
		p.emitEvent("deploy:step", map[string]string{"step": stepName, "status": status})
	}
}

type RemoteDbCredentials struct {
	User     string
	Password string
	Port     int
}

func discoverRemoteDbCredentials(client *sshclient.Client, p *Pipeline) RemoteDbCredentials {
	var creds RemoteDbCredentials
	raw, _ := client.RunCommand("cat /opt/skiff/data/surrealdb/info.json 2>/dev/null || echo '{}'")
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return creds
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return creds
	}
	if u, ok := parsed["user"].(string); ok {
		creds.User = u
	}
	if pw, ok := parsed["password"].(string); ok {
		creds.Password = pw
	}
	if port, ok := parsed["port"].(float64); ok {
		creds.Port = int(port)
	}
	if creds.Port == 0 {
		creds.Port = 8000
	}
	if creds.User != "" {
		p.log(fmt.Sprintf("  [INFO] Discovered VPS database credentials for user '%s'", creds.User))
	}
	return creds
}

func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return strings.Contains(rawURL, "127.0.0.1") || strings.Contains(rawURL, "localhost")
	}
	h := u.Hostname()
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func autoRollbackEnabled(project store.ProjectConfig) bool {
	if project.AutoRollback == nil {
		return true
	}
	return *project.AutoRollback
}

func safeReleaseID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || s == "." || s == ".." || !safeReleaseIDRegexp.MatchString(s) {
		return ""
	}
	return s
}

func generateReleaseID() string {
	ts := time.Now().UTC().Format("20060102_150405")
	b := make([]byte, 2)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%s_%04d", ts, time.Now().UnixNano()%10000)
	}
	return fmt.Sprintf("%s_%s", ts, hex.EncodeToString(b))
}

func buildLinkSharedScript(project store.ProjectConfig, sharedDir, releaseDir string) (string, bool) {
	var sb strings.Builder
	hasDotEnv := false
	for _, item := range project.SharedFiles {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if item == ".env" {
			hasDotEnv = true
		}
		sb.WriteString(fmt.Sprintf("ln -sfn %s %s && ",
			shellQuote(fmt.Sprintf("%s/%s", sharedDir, item)),
			shellQuote(fmt.Sprintf("%s/%s", releaseDir, item))))
	}
	if !hasDotEnv {
		sb.WriteString(fmt.Sprintf("ln -sfn %s %s && ",
			shellQuote(fmt.Sprintf("%s/.env", sharedDir)),
			shellQuote(fmt.Sprintf("%s/.env", releaseDir))))
	}
	return sb.String(), !hasDotEnv
}

func buildActivationScript(project store.ProjectConfig, appDir, sharedDir, releaseDir string) (string, bool) {
	linkPart, autoLinkedEnv := buildLinkSharedScript(project, sharedDir, releaseDir)
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("(chmod +x %s/* 2>/dev/null || true) && ", shellQuote(releaseDir)))
	sb.WriteString(linkPart)
	sb.WriteString(fmt.Sprintf("ln -sfn %s %s",
		shellQuote(releaseDir), shellQuote(fmt.Sprintf("%s/current", appDir))))
	if restart := strings.TrimSpace(project.RestartCommand); restart != "" {
		sb.WriteString(fmt.Sprintf(" && ( %s )", restart))
	}
	return sb.String(), autoLinkedEnv
}

func buildRollbackCommand(appDir, targetRelease, restartCommand string) string {
	targetDir := fmt.Sprintf("%s/releases/%s", appDir, targetRelease)
	currentLink := fmt.Sprintf("%s/current", appDir)
	cmd := fmt.Sprintf("[ -d %s ] && ln -sfn %s %s",
		shellQuote(targetDir),
		shellQuote(targetDir),
		shellQuote(currentLink))
	if restart := strings.TrimSpace(restartCommand); restart != "" {
		cmd += fmt.Sprintf(" && ( %s )", restart)
	}
	return cmd
}

// buildPruneScript deletes old releases while always protecting the active
// current symlink target (and prevRelease when keep >= 2).
func buildPruneScript(appDir, prevRelease string, keep int) string {
	if keep <= 0 {
		keep = 3
	}
	releasesDir := fmt.Sprintf("%s/releases", appDir)
	currentLink := fmt.Sprintf("%s/current", appDir)
	prevSafe := ""
	if keep >= 2 {
		prevSafe = safeReleaseID(prevRelease)
	}
	return fmt.Sprintf(
		`cd %s || exit 0; `+
			`CURR=$(readlink %s 2>/dev/null || true); `+
			`CURR_BASE=""; [ -n "$CURR" ] && CURR_BASE=$(basename "$CURR"); `+
			`PREV_BASE=%s; `+
			`KEPT=0; `+
			`for d in $(ls -1dt * 2>/dev/null); do `+
			`[ -d "$d" ] || continue; `+
			`if [ -n "$CURR_BASE" ] && [ "$d" = "$CURR_BASE" ]; then KEPT=$((KEPT+1)); continue; fi; `+
			`if [ -n "$PREV_BASE" ] && [ "$d" = "$PREV_BASE" ]; then KEPT=$((KEPT+1)); continue; fi; `+
			`if [ "$KEPT" -lt %d ]; then KEPT=$((KEPT+1)); else rm -rf -- "./$d"; fi; `+
			`done`,
		shellQuote(releasesDir),
		shellQuote(currentLink),
		shellQuote(prevSafe),
		keep,
	)
}

func (p *Pipeline) cleanupFailedRelease(client *sshclient.Client, appDir, prevRelease, failedReleaseDir string) {
	if failedReleaseDir == "" || !strings.HasPrefix(failedReleaseDir, appDir+"/releases/") {
		return
	}
	if prevSafe := safeReleaseID(prevRelease); prevSafe != "" && failedReleaseDir == fmt.Sprintf("%s/releases/%s", appDir, prevSafe) {
		return
	}
	_, _ = client.RunCommand(fmt.Sprintf("rm -rf -- %s", shellQuote(failedReleaseDir)))
}

func (p *Pipeline) rollbackFailedRelease(client *sshclient.Client, project store.ProjectConfig, appDir, prevRelease, failedReleaseDir, reason string) error {
	prevSafe := safeReleaseID(prevRelease)
	if prevSafe == "" || !autoRollbackEnabled(project) {
		return fmt.Errorf("%s", reason)
	}
	p.log(fmt.Sprintf("  [ROLLBACK] %s — reverting current/ to '%s'...", reason, prevSafe))
	rbCmd := buildRollbackCommand(appDir, prevSafe, project.RestartCommand)
	if out, rbErr := client.RunCommand(rbCmd); rbErr != nil {
		if strings.TrimSpace(out) != "" {
			p.log("  [ROLLBACK] " + strings.TrimSpace(out))
		}
		return fmt.Errorf("%s (auto-rollback to '%s' also failed: %v)", reason, prevSafe, rbErr)
	}
	p.cleanupFailedRelease(client, appDir, prevSafe, failedReleaseDir)
	p.log(fmt.Sprintf("  [ROLLBACK] Reverted to '%s' and removed failed release.", prevSafe))
	return fmt.Errorf("%s (automatically rolled back to '%s')", reason, prevSafe)
}

func (p *Pipeline) verifyHealth(ctx context.Context, client *sshclient.Client, project store.ProjectConfig) bool {
	if isLoopbackURL(project.HealthURL) {
		p.log(fmt.Sprintf("Probing loopback endpoint on VPS via SSH: %s", project.HealthURL))
		for i := 1; i <= 6; i++ {
			select {
			case <-ctx.Done():
				p.log("Verification cancelled.")
				return false
			case <-time.After(1 * time.Second):
			}
			curlCmd := fmt.Sprintf("curl -s -o /dev/null -w '%%{http_code}' -m 3 %s 2>/dev/null || echo 'ERR'",
				shellQuote(project.HealthURL))
			out, err := client.RunCommand(curlCmd)
			code := strings.TrimSpace(out)
			if err == nil && len(code) == 3 && strings.HasPrefix(code, "2") {
				p.log(fmt.Sprintf("Health check verified over SSH (HTTP %s)", code))
				return true
			}
			p.log(fmt.Sprintf("Attempt %d/6: waiting for local backend (code: %s)...", i, code))
		}
		return false
	}

	p.log(fmt.Sprintf("Probing public health endpoint from desktop: %s", project.HealthURL))
	httpClient := &http.Client{Timeout: 5 * time.Second}
	for i := 1; i <= 6; i++ {
		select {
		case <-ctx.Done():
			p.log("Verification cancelled.")
			return false
		case <-time.After(1 * time.Second):
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, project.HealthURL, nil)
		if err != nil {
			continue
		}
		resp, err := httpClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				p.log(fmt.Sprintf("Health check verified (HTTP %d)", resp.StatusCode))
				return true
			}
		}
		p.log(fmt.Sprintf("Attempt %d/6: waiting for server response...", i))
	}
	return false
}

func (p *Pipeline) Execute(project store.ProjectConfig) error {
	ctx, err := p.Begin(project.ID)
	if err != nil {
		return err
	}
	defer p.End(project.ID)
	return p.ExecuteContext(ctx, project)
}

func (p *Pipeline) ExecuteContext(ctx context.Context, project store.ProjectConfig) error {
	p.log(fmt.Sprintf("=== Initiating Deployment for '%s' ===", project.Name))

	appDir := strings.TrimRight(strings.TrimSpace(project.AppDir), "/")
	if appDir == "" {
		return fmt.Errorf("project appDir is empty")
	}

	// 1. Resolve Server
	server, err := p.store.GetServer(project.ServerID)
	if err != nil {
		return err
	}

	// 2. Preflight SSH Check
	p.step("preflight", "running")
	p.log(fmt.Sprintf("Connecting to %s@%s:%d...", server.User, server.Host, server.Port))
	client, err := sshclient.NewClient(*server)
	if err != nil {
		p.step("preflight", "failed")
		return fmt.Errorf("ssh connection failed: %w", err)
	}
	defer client.Close()

	if err := ctx.Err(); err != nil {
		p.step("preflight", "failed")
		return fmt.Errorf("deployment cancelled: %w", err)
	}

	releaseID := generateReleaseID()
	releaseDir := fmt.Sprintf("%s/releases/%s", appDir, releaseID)
	sharedDir := fmt.Sprintf("%s/shared", appDir)

	setupCmd := fmt.Sprintf("mkdir -p %s %s", shellQuote(releaseDir), shellQuote(sharedDir))
	for _, s := range project.SharedFiles {
		if strings.Contains(s, "/") {
			setupCmd += fmt.Sprintf(" %s", shellQuote(fmt.Sprintf("%s/%s", sharedDir, s)))
		}
	}
	if _, err := client.RunCommand(setupCmd); err != nil {
		p.step("preflight", "failed")
		return fmt.Errorf("remote directory setup failed: %w", err)
	}

	// Capture the currently active release before touching current/ so we can
	// roll back safely if activation or verification fails.
	prevCmd := fmt.Sprintf("CURR=$(readlink %s 2>/dev/null || true); if [ -n \"$CURR\" ]; then basename \"$CURR\"; fi",
		shellQuote(appDir+"/current"))
	prevOut, _ := client.RunCommand(prevCmd)
	prevRelease := safeReleaseID(prevOut)
	if prevRelease == releaseID {
		prevRelease = ""
	}
	if prevRelease != "" {
		p.log(fmt.Sprintf("  [INFO] Active release before deploy: %s", prevRelease))
	}

	// Initialize shared/.env if configured on the project and not yet present on the VPS
	envContent := strings.TrimSpace(project.Env)
	if envContent == "" && len(project.EnvVars) > 0 {
		var sb strings.Builder
		for _, ev := range project.EnvVars {
			if ev.Key != "" {
				val := ev.Value
				if strings.ContainsAny(val, " \t\n\r#\"'") && !(strings.HasPrefix(val, "\"") && strings.HasSuffix(val, "\"")) {
					val = fmt.Sprintf("\"%s\"", strings.ReplaceAll(val, `"`, `\"`))
				}
				sb.WriteString(fmt.Sprintf("%s=%s\n", ev.Key, val))
			}
		}
		envContent = sb.String()
	}

	if envContent != "" {
		remoteEnvCheck := fmt.Sprintf("[ -f %s ] && echo EXISTS || echo MISSING", shellQuote(sharedDir+"/.env"))
		checkOut, _ := client.RunCommand(remoteEnvCheck)
		if strings.TrimSpace(checkOut) == "MISSING" {
			p.log("  [INFO] Initializing remote shared/.env with configured project environment variables")
			encoded := base64.StdEncoding.EncodeToString([]byte(envContent))
			writeCmd := fmt.Sprintf("echo '%s' | base64 -d > %s && chmod 600 %s",
				encoded, shellQuote(sharedDir+"/.env"), shellQuote(sharedDir+"/.env"))
			if _, err := client.RunCommand(writeCmd); err != nil {
				p.log(fmt.Sprintf("  [WARNING] Could not initialize shared/.env: %s", err))
			}
		}
	}

	dbCreds := discoverRemoteDbCredentials(client, p)
	p.step("preflight", "success")

	// 3. Run Local Build Steps
	p.step("build", "running")
	for idx, b := range project.BuildSteps {
		if err := ctx.Err(); err != nil {
			p.step("build", "failed")
			p.cleanupFailedRelease(client, appDir, prevRelease, releaseDir)
			return fmt.Errorf("deployment cancelled during build: %w", err)
		}
		p.log(fmt.Sprintf("[%d/%d] Executing: %s", idx+1, len(project.BuildSteps), b.Name))
		err := p.builder.RunCommandContext(ctx, project.LocalPath, b.Command, func(line string) {
			p.log("  " + line)
		})
		if err != nil {
			p.step("build", "failed")
			p.cleanupFailedRelease(client, appDir, prevRelease, releaseDir)
			return fmt.Errorf("local build failed: %w", err)
		}
	}
	p.step("build", "success")

	if err := ctx.Err(); err != nil {
		p.step("transfer", "failed")
		p.cleanupFailedRelease(client, appDir, prevRelease, releaseDir)
		return fmt.Errorf("deployment cancelled before transfer: %w", err)
	}

	// 4. In-Memory Streaming Transfer (Tar-over-SSH)
	p.step("transfer", "running")
	p.log(fmt.Sprintf("Streaming build artifacts to %s...", releaseDir))
	err = client.StreamTarOverSSH(project.LocalPath, project.Artifacts, releaseDir, func(msg string) {
		p.log("  " + msg)
	})
	if err != nil {
		p.step("transfer", "failed")
		p.cleanupFailedRelease(client, appDir, prevRelease, releaseDir)
		return fmt.Errorf("artifact transfer failed: %w", err)
	}
	p.step("transfer", "success")

	// Link shared files (including .env) into releaseDir before setup steps so
	// setup/migration scripts can read relative paths like ./.env directly.
	if linkPart, autoLinked := buildLinkSharedScript(project, sharedDir, releaseDir); linkPart != "" {
		if autoLinked {
			p.log("  [INFO] Linking shared/.env into release automatically")
		}
		if _, err := client.RunCommand(strings.TrimSuffix(linkPart, " && ")); err != nil {
			p.step("setup", "failed")
			p.cleanupFailedRelease(client, appDir, prevRelease, releaseDir)
			return fmt.Errorf("failed linking shared files into release: %w", err)
		}
	}

	// 5. Remote Setup & Migrations
	if len(project.RemoteSetupSteps) > 0 {
		p.step("setup", "running")
		p.log(fmt.Sprintf("Executing %d remote setup step(s)...", len(project.RemoteSetupSteps)))

		envPrefix := fmt.Sprintf(
			"export SKIFF_APP_DIR=%s SKIFF_RELEASE_DIR=%s SKIFF_SHARED_DIR=%s "+
				"SURREAL_USER=%s SURREAL_PASS=%s SURREAL_PORT=%d SURREAL_ENDPOINT=%s "+
				"SKIFF_DB_USER=%s SKIFF_DB_PASS=%s SKIFF_DB_PORT=%d; ",
			shellQuote(appDir), shellQuote(releaseDir), shellQuote(sharedDir),
			shellQuote(dbCreds.User), shellQuote(dbCreds.Password), dbCreds.Port,
			shellQuote(fmt.Sprintf("http://127.0.0.1:%d", dbCreds.Port)),
			shellQuote(dbCreds.User), shellQuote(dbCreds.Password), dbCreds.Port,
		)

		// Source the app's shared/.env (server-side truth) into setup steps so
		// scripts see the same values the systemd unit will run with. Exported
		// SKIFF_*/SURREAL_* above act as bootstrapping defaults when the file
		// (or individual keys) is absent.
		sourceSharedEnv := fmt.Sprintf("if [ -f %s ]; then set -a; . %s || true; set +a; fi; ",
			shellQuote(sharedDir+"/.env"), shellQuote(sharedDir+"/.env"))
		if out, _ := client.RunCommand(fmt.Sprintf("[ -f %s ] && echo PRESENT || echo ABSENT", shellQuote(sharedDir+"/.env"))); strings.TrimSpace(out) == "PRESENT" {
			p.log("  [INFO] Sourcing shared/.env into remote setup environment")
		}

		for idx, s := range project.RemoteSetupSteps {
			if err := ctx.Err(); err != nil {
				p.step("setup", "failed")
				p.cleanupFailedRelease(client, appDir, prevRelease, releaseDir)
				return fmt.Errorf("deployment cancelled during remote setup: %w", err)
			}
			p.log(fmt.Sprintf("[Remote %d/%d] %s", idx+1, len(project.RemoteSetupSteps), s.Name))
			remoteCmd := fmt.Sprintf("cd %s && (chmod +x *.sh 2>/dev/null || true) && %s%s( %s )",
				shellQuote(releaseDir), envPrefix, sourceSharedEnv, s.Command)

			out, err := client.RunCommand(remoteCmd)
			if strings.TrimSpace(out) != "" {
				for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
					p.log("  " + line)
				}
			}
			if err != nil {
				p.step("setup", "failed")
				p.cleanupFailedRelease(client, appDir, prevRelease, releaseDir)
				return fmt.Errorf("remote setup step '%s' failed: %w", s.Name, err)
			}
		}
		p.step("setup", "success")
	} else {
		p.step("setup", "skipped")
	}

	if err := ctx.Err(); err != nil {
		p.step("activate", "failed")
		p.cleanupFailedRelease(client, appDir, prevRelease, releaseDir)
		return fmt.Errorf("deployment cancelled before activation: %w", err)
	}

	// 6. Atomic Link Activation & Restart (fail-fast with &&, no trailing || true)
	p.step("activate", "running")
	p.log("Updating atomic symlinks and restarting services...")

	activateScript, _ := buildActivationScript(project, appDir, sharedDir, releaseDir)
	if out, err := client.RunCommand(activateScript); err != nil {
		if strings.TrimSpace(out) != "" {
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				p.log("  " + line)
			}
		}
		p.step("activate", "failed")
		return p.rollbackFailedRelease(
			client, project, appDir, prevRelease, releaseDir,
			fmt.Sprintf("activation script failed: %v", err),
		)
	}

	// Synchronize Caddy routing and open firewall port
	if err := syncCaddyRoute(client, p, project, server.Host); err != nil {
		p.log(fmt.Sprintf("  [WARNING] Caddy route sync: %s", err))
	}
	p.step("activate", "success")

	// 7. Verification Probe (Loopback probes run over SSH on the VPS)
	if project.HealthURL != "" {
		p.step("verify", "running")
		if !p.verifyHealth(ctx, client, project) {
			if autoRollbackEnabled(project) && prevRelease != "" {
				p.step("verify", "failed")
				return p.rollbackFailedRelease(
					client, project, appDir, prevRelease, releaseDir,
					fmt.Sprintf("health probe failed for %s", project.HealthURL),
				)
			}
			p.step("verify", "warning")
			if prevRelease == "" {
				p.log("Warning: health probe failed (no previous release available for auto-rollback).")
			} else {
				p.log("Warning: health probe failed (auto-rollback disabled for this recipe).")
			}
		} else {
			p.step("verify", "success")
		}
	} else {
		p.step("verify", "skipped")
	}

	// 8. Active-release-safe pruning (only after activation + verification succeed)
	pruneCmd := buildPruneScript(appDir, prevRelease, project.KeepReleases)
	if _, err := client.RunCommand(pruneCmd); err != nil {
		p.log(fmt.Sprintf("  [WARNING] Old release pruning failed: %s", err))
	}

	p.log(fmt.Sprintf("==> Deployment %s successfully completed!", releaseID))
	if p.emitEvent != nil {
		p.emitEvent("deploy:done", map[string]any{
			"projectId": project.ID,
			"releaseId": releaseID,
		})
	}
	return nil
}

func (p *Pipeline) Rollback(project store.ProjectConfig) error {
	appDir := strings.TrimRight(strings.TrimSpace(project.AppDir), "/")
	if appDir == "" {
		return fmt.Errorf("project appDir is empty")
	}
	server, err := p.store.GetServer(project.ServerID)
	if err != nil {
		return err
	}
	client, err := sshclient.NewClient(*server)
	if err != nil {
		return err
	}
	defer client.Close()

	cmd := fmt.Sprintf("cd %s && ls -1dt * 2>/dev/null | sed -n '2p'", shellQuote(fmt.Sprintf("%s/releases", appDir)))
	prevRelease, err := client.RunCommand(cmd)
	target := safeReleaseID(prevRelease)
	if err != nil || target == "" {
		return fmt.Errorf("no previous release available for rollback")
	}

	p.log(fmt.Sprintf("Rolling back to release: %s", target))

	rollbackCmd := buildRollbackCommand(appDir, target, project.RestartCommand)
	_, err = client.RunCommand(rollbackCmd)
	return err
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func escapeERE(s string) string {
	const specials = `\.^$*+?()[]{}|`
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(specials, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func sanitizeSnippetName(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		return "app"
	}
	return b.String()
}

func projectSlug(project store.ProjectConfig) string {
	if project.AppDir != "" {
		clean := filepath.Clean(project.AppDir)
		base := filepath.Base(clean)
		if base != "" && base != "." && base != "/" {
			return sanitizeSnippetName(base)
		}
	}
	return sanitizeSnippetName(project.Name)
}

func syncCaddyRoute(client *sshclient.Client, p *Pipeline, project store.ProjectConfig, serverHost string) error {
	port := project.TargetPort
	if port <= 0 {
		port = 8080
	}
	tlsMode := project.TLSMode
	if tlsMode != "http" && tlsMode != "none" {
		tlsMode = "auto"
	}
	domain := strings.TrimSpace(project.Domain)
	slug := projectSlug(project)

	// Open target port in UFW if present
	_, _ = client.RunCommand(fmt.Sprintf("ufw allow %d/tcp comment 'Skiff App Port' >/dev/null 2>&1 || true", port))

	// Check if another snippet already owns http://<serverHost> to prevent ambiguous site definition
	checkIPConflictCmd := fmt.Sprintf(
		`grep -El -- %s /opt/skiff/caddy/conf.d/*.caddy 2>/dev/null | grep -Fv -- %s || true`,
		shellQuote("http://"+escapeERE(serverHost)+"([[:space:],{]|$)"),
		shellQuote("/"+slug+".caddy"))
	existingOwner, _ := client.RunCommand(checkIPConflictCmd)
	existingOwner = strings.TrimSpace(existingOwner)

	includeDirectIP := existingOwner == ""

	var snippet string
	if domain == "" || tlsMode == "none" {
		if includeDirectIP && serverHost != "" {
			snippet = fmt.Sprintf("http://%s {\n\treverse_proxy 127.0.0.1:%d\n}\n", serverHost, port)
		} else {
			snippet = fmt.Sprintf(":%d {\n\treverse_proxy 127.0.0.1:%d\n}\n", port, port)
		}
	} else if tlsMode == "http" {
		if includeDirectIP && serverHost != "" && serverHost != domain {
			snippet = fmt.Sprintf("http://%s, http://%s {\n\treverse_proxy 127.0.0.1:%d\n}\n", domain, serverHost, port)
		} else {
			snippet = fmt.Sprintf("http://%s {\n\treverse_proxy 127.0.0.1:%d\n}\n", domain, port)
		}
	} else {
		// Auto TLS for domain, plain HTTP port 80 for server IP
		if includeDirectIP && serverHost != "" && serverHost != domain {
			snippet = fmt.Sprintf("%s {\n\treverse_proxy 127.0.0.1:%d\n}\n\nhttp://%s {\n\treverse_proxy 127.0.0.1:%d\n}\n",
				domain, port, serverHost, port)
		} else {
			snippet = fmt.Sprintf("%s {\n\treverse_proxy 127.0.0.1:%d\n}\n", domain, port)
		}
	}

	if !includeDirectIP && serverHost != "" {
		p.log(fmt.Sprintf("  [INFO] http://%s is already routed by another snippet. Skipping IP block for '%s'.", serverHost, slug))
	}

	p.log(fmt.Sprintf("  Syncing Caddy route for '%s' (port %d)...", slug, port))

	encoded := base64.StdEncoding.EncodeToString([]byte(snippet))
	setup := `mkdir -p /opt/skiff/caddy/conf.d /etc/caddy; ` +
		`if ! grep -q '/opt/skiff/caddy/conf.d' /etc/caddy/Caddyfile 2>/dev/null; then ` +
		`echo 'import /opt/skiff/caddy/conf.d/*.caddy' >> /etc/caddy/Caddyfile; fi`
	if _, err := client.RunCommand(setup); err != nil {
		return err
	}
	snippetPath := shellQuote(fmt.Sprintf("/opt/skiff/caddy/conf.d/%s.caddy", slug))
	writeCmd := fmt.Sprintf("echo %s | base64 -d > %s", shellQuote(encoded), snippetPath)
	if _, err := client.RunCommand(writeCmd); err != nil {
		return err
	}

	// Validate config, with fallback if validate fails
	if out, err := client.RunCommand("caddy validate --config /etc/caddy/Caddyfile 2>&1"); err != nil {
		fallbackSnippet := fmt.Sprintf("%s {\n\treverse_proxy 127.0.0.1:%d\n}\n", domain, port)
		if domain == "" {
			fallbackSnippet = fmt.Sprintf(":%d {\n\treverse_proxy 127.0.0.1:%d\n}\n", port, port)
		}
		fallbackEncoded := base64.StdEncoding.EncodeToString([]byte(fallbackSnippet))
		_, _ = client.RunCommand(fmt.Sprintf("echo %s | base64 -d > %s", shellQuote(fallbackEncoded), snippetPath))
		if outRetry, errRetry := client.RunCommand("caddy validate --config /etc/caddy/Caddyfile 2>&1"); errRetry != nil {
			return fmt.Errorf("caddy config invalid: %s", strings.TrimSpace(out))
		} else {
			_ = outRetry
		}
	}

	if _, err := client.RunCommand("systemctl reload caddy >/dev/null 2>&1 || systemctl restart caddy"); err != nil {
		return err
	}
	p.log("  Caddy route synced and reloaded.")
	return nil
}
