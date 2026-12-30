package sshclient

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"skiff/pkg/store"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

var knownHostsMu sync.Mutex

func knownHostsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".skiff")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return filepath.Join(dir, "known_hosts"), nil
}

// tofuHostKeyCallback implements Trust-On-First-Use SSH host key verification
// backed by ~/.skiff/known_hosts. Unknown hosts are recorded on first connect;
// changed host keys are rejected to prevent MITM attacks.
func tofuHostKeyCallback() ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		knownHostsMu.Lock()
		defer knownHostsMu.Unlock()

		khPath, err := knownHostsPath()
		if err != nil {
			return fmt.Errorf("failed resolving known_hosts path: %w", err)
		}

		f, err := os.OpenFile(khPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return fmt.Errorf("failed opening known_hosts: %w", err)
		}
		_ = f.Close()

		cb, err := knownhosts.New(khPath)
		if err != nil {
			return fmt.Errorf("failed parsing known_hosts (%s): %w", khPath, err)
		}

		if err := cb(hostname, remote, key); err == nil {
			return nil
		} else {
			var keyErr *knownhosts.KeyError
			if errors.As(err, &keyErr) {
				if len(keyErr.Want) > 0 {
					return fmt.Errorf(
						"SSH host key changed for %s (got %s) — possible MITM or rebuilt VPS; verify fingerprint before removing the old entry in %s",
						hostname, ssh.FingerprintSHA256(key), khPath,
					)
				}
				line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key)
				wf, werr := os.OpenFile(khPath, os.O_APPEND|os.O_WRONLY, 0600)
				if werr != nil {
					return fmt.Errorf("failed persisting host key to %s: %w", khPath, werr)
				}
				defer wf.Close()
				if _, werr := fmt.Fprintln(wf, line); werr != nil {
					return fmt.Errorf("failed writing host key to %s: %w", khPath, werr)
				}
				return nil
			}
			return fmt.Errorf("host key verification failed for %s: %w", hostname, err)
		}
	}
}

type Telemetry struct {
	TotalRAMMB int     `json:"totalRamMb"`
	UsedRAMMB  int     `json:"usedRamMb"`
	RAMPercent float64 `json:"ramPercent"`
	DiskUsed   string  `json:"diskUsed"`
	DiskAvail  string  `json:"diskAvail"`
	Uptime     string  `json:"uptime"`
	LoadAvg    string  `json:"loadAvg"`

	// Bandwidth counters aggregated across physical/virtual adapters.
	RxFormatted      string  `json:"rxFormatted"`
	TxFormatted      string  `json:"txFormatted"`
	BandwidthTotal   string  `json:"bandwidthTotal"`
	BandwidthBytes   int64   `json:"bandwidthBytes"`
	BandwidthLimitGB int     `json:"bandwidthLimitGb"`
	BandwidthPercent float64 `json:"bandwidthPercent"`
}

type Client struct {
	config store.ServerConfig
	client *ssh.Client
}

func NewClient(cfg store.ServerConfig) (*Client, error) {
	var authMethod ssh.AuthMethod

	if cfg.AuthType == "password" {
		authMethod = ssh.Password(cfg.Password)
	} else {
		var keyBytes []byte
		var err error
		if cfg.KeyContent != "" {
			keyBytes = []byte(cfg.KeyContent)
		} else if cfg.KeyPath != "" {
			keyBytes, err = os.ReadFile(cfg.KeyPath)
			if err != nil {
				return nil, fmt.Errorf("failed reading private key: %w", err)
			}
		} else {
			return nil, fmt.Errorf("no key path or content provided")
		}

		signer, err := ssh.ParsePrivateKey(keyBytes)
		if err != nil {
			return nil, fmt.Errorf("failed parsing private key: %w", err)
		}
		authMethod = ssh.PublicKeys(signer)
	}

	sshConfig := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            []ssh.AuthMethod{authMethod},
		HostKeyCallback: tofuHostKeyCallback(),
		Timeout:         10 * time.Second,
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	client, err := ssh.Dial("tcp", addr, sshConfig)
	if err != nil {
		return nil, fmt.Errorf("ssh dial error to %s: %w", addr, err)
	}

	return &Client{config: cfg, client: client}, nil
}

func (c *Client) Close() error {
	if c.client != nil {
		return c.client.Close()
	}
	return nil
}

// GetRawSSHClient exposes the underlying SSH connection for advanced
// session handling (e.g. stdin-pipe script streaming).
func (c *Client) GetRawSSHClient() *ssh.Client {
	return c.client
}

// SigINT returns the SSH interrupt signal for cancelling remote sessions.
func SigINT() ssh.Signal {
	return ssh.SIGINT
}

func (c *Client) RunCommand(cmd string) (string, error) {
	session, err := c.client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	err = session.Run(cmd)
	if err != nil {
		return stdout.String(), fmt.Errorf("%s: %s", err, stderr.String())
	}
	return stdout.String(), nil
}

func (c *Client) StreamLogs(cmd string, onLine func(string), stopChan <-chan struct{}) error {
	session, err := c.client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()

	stdout, err := session.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		return err
	}

	if err := session.Start(cmd); err != nil {
		return err
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		scannerOut := bufio.NewScanner(io.MultiReader(stdout, stderr))
		for scannerOut.Scan() {
			onLine(scannerOut.Text())
		}
	}()

	select {
	case <-stopChan:
		_ = session.Signal(ssh.SIGINT)
		_ = session.Close()
		<-done
	case <-done:
	}

	return nil
}

func formatBandwidthBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

func (c *Client) GetTelemetry() (*Telemetry, error) {
	// Query meminfo, df, uptime, and live network counters from /proc/net/dev
	// in a single SSH round-trip. Loopback, docker/veth and bridge interfaces
	// are excluded so only real uplink traffic is counted.
	cmd := `sh -c 'cat /proc/meminfo | grep -E "MemTotal|MemAvailable"; echo "---"; df -h / | tail -n 1; echo "---"; uptime; echo "---"; awk "NR>2 {if (\$1 !~ /lo:|docker|veth|br-/) {rx+=\$2; tx+=\$10}} END {printf \"%d %d\", rx, tx}" /proc/net/dev 2>/dev/null || echo "0 0"'`
	out, err := c.RunCommand(cmd)
	if err != nil {
		return nil, err
	}

	parts := strings.Split(out, "---")
	if len(parts) < 3 {
		return nil, fmt.Errorf("unexpected telemetry output format")
	}

	tele := &Telemetry{
		BandwidthLimitGB: c.config.BandwidthLimitGB,
	}

	// Parse RAM
	var memTotal, memAvail int
	scanner := bufio.NewScanner(strings.NewReader(parts[0]))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				memTotal, _ = strconv.Atoi(fields[1])
			}
		} else if strings.HasPrefix(line, "MemAvailable:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				memAvail, _ = strconv.Atoi(fields[1])
			}
		}
	}

	if memTotal > 0 {
		tele.TotalRAMMB = memTotal / 1024
		usedKB := memTotal - memAvail
		tele.UsedRAMMB = usedKB / 1024
		tele.RAMPercent = (float64(usedKB) / float64(memTotal)) * 100.0
	}

	// Parse Disk
	diskFields := strings.Fields(strings.TrimSpace(parts[1]))
	if len(diskFields) >= 4 {
		tele.DiskUsed = diskFields[2]
		tele.DiskAvail = diskFields[3]
	}

	// Parse Uptime
	tele.Uptime = strings.TrimSpace(parts[2])

	// Parse Bandwidth (RX + TX bytes aggregated across physical adapters)
	if len(parts) >= 4 {
		netFields := strings.Fields(strings.TrimSpace(parts[3]))
		if len(netFields) >= 2 {
			rxBytes, _ := strconv.ParseInt(netFields[0], 10, 64)
			txBytes, _ := strconv.ParseInt(netFields[1], 10, 64)
			totalBytes := rxBytes + txBytes

			tele.RxFormatted = formatBandwidthBytes(rxBytes)
			tele.TxFormatted = formatBandwidthBytes(txBytes)
			tele.BandwidthTotal = formatBandwidthBytes(totalBytes)
			tele.BandwidthBytes = totalBytes

			if tele.BandwidthLimitGB > 0 {
				limitBytes := int64(tele.BandwidthLimitGB) * 1024 * 1024 * 1024
				tele.BandwidthPercent = (float64(totalBytes) / float64(limitBytes)) * 100.0
			}
		}
	}

	if tele.BandwidthTotal == "" {
		tele.BandwidthTotal = "0 B"
		tele.RxFormatted = "0 B"
		tele.TxFormatted = "0 B"
	}

	return tele, nil
}
