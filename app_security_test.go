package main

import "testing"

func TestValidateDBType(t *testing.T) {
	cases := map[string]string{
		"surrealdb":  "surrealdb",
		"postgres":   "postgres",
		"postgresql": "postgres",
		"mysql":      "mysql",
		"mariadb":    "mysql",
	}
	for in, want := range cases {
		got, err := validateDBType(in)
		if err != nil || got != want {
			t.Fatalf("validateDBType(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "../etc", "postgres;id", "sqlite", "mysql/../../root"} {
		if _, err := validateDBType(bad); err == nil {
			t.Fatalf("expected error for dbType %q", bad)
		}
	}
}

func TestValidateServiceName(t *testing.T) {
	for _, ok := range []string{"caddy", "surrealdb", "esper-server.service", "worker@1"} {
		if _, err := validateServiceName(ok); err != nil {
			t.Fatalf("expected valid service name %q, got err: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-f", "caddy;reboot", "caddy status", "../caddy", "a/b"} {
		if _, err := validateServiceName(bad); err == nil {
			t.Fatalf("expected invalid service name %q to be rejected", bad)
		}
	}
}

func TestIsSafeReleaseID(t *testing.T) {
	if !isSafeReleaseID("20261230_105000_ab12") {
		t.Fatal("expected valid release ID to pass")
	}
	for _, bad := range []string{"", ".", "..", "../r1", "r1;id", "a b"} {
		if isSafeReleaseID(bad) {
			t.Fatalf("expected unsafe release ID %q to be rejected", bad)
		}
	}
}

func TestEscapeERE(t *testing.T) {
	if got := escapeERE("192.168.1.10"); got != `192\.168\.1\.10` {
		t.Fatalf("got %q", got)
	}
	if got := escapeERE("a[b]+(c)?"); got != `a\[b\]\+\(c\)\?` {
		t.Fatalf("got %q", got)
	}
}
