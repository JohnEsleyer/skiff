package bootstrap

import (
	"strings"
	"testing"
)

func TestSurrealBootstrapHidesCredentialsAndSanitizes(t *testing.T) {
	script := GenerateScript(StackConfig{
		StackType:      "surrealdb",
		Version:        "v3.3.0; rm -rf /",
		DbUser:         "admin",
		DbPassword:     "s3cr3t$PASS",
		SurrealStorage: "rocksdb;id",
		InstallCaddy:   false,
		EnableSwap:     false,
	})

	if strings.Contains(script, "rm -rf /") {
		t.Fatal("unsanitized version leaked into bootstrap script")
	}
	if strings.Contains(script, "rocksdb;id") {
		t.Fatal("unsanitized surrealStorage leaked into bootstrap script")
	}
	if !strings.Contains(script, "EnvironmentFile=/opt/skiff/data/surrealdb/env") {
		t.Fatal("expected SurrealDB unit to use EnvironmentFile")
	}
	if strings.Contains(script, "--pass") {
		t.Fatal("SurrealDB ExecStart must not expose --pass on command line")
	}
	if !strings.Contains(script, "chmod 600 /opt/skiff/data/surrealdb/env") {
		t.Fatal("expected chmod 600 on surrealdb env file")
	}
	if !strings.Contains(script, "chmod 600 /opt/skiff/data/surrealdb/info.json") {
		t.Fatal("expected chmod 600 on surrealdb info.json")
	}
}

func TestPostgresAndMariaDBUseQuotedHeredocAndSafeIdents(t *testing.T) {
	pg := GenerateScript(StackConfig{
		StackType:  "postgres",
		Version:    "17;id",
		DbUser:     "bad;user",
		DbName:     "bad-db",
		DbPassword: "abc$def'ghi",
	})
	if strings.Contains(pg, "17;id") || strings.Contains(pg, "bad;user") || strings.Contains(pg, "bad-db") {
		t.Fatalf("unsafe postgres inputs leaked into script:\n%s", pg)
	}
	if !strings.Contains(pg, "psql <<'SKIFFSQL'") {
		t.Fatal("expected single-quoted heredoc for postgres SQL")
	}
	if !strings.Contains(pg, "PASSWORD 'abc$def''ghi'") {
		t.Fatal("expected literal $ and escaped single quote in postgres SQL")
	}
	if !strings.Contains(pg, "chmod 600 /opt/skiff/data/postgres/info.json") {
		t.Fatal("expected chmod 600 on postgres info.json")
	}

	my := GenerateScript(StackConfig{
		StackType:  "mysql",
		Version:    "11.8;id",
		DbUser:     "bad;user",
		DbName:     "bad db",
		DbPassword: `abc$def\'ghi`,
	})
	if strings.Contains(my, "11.8;id") || strings.Contains(my, "bad;user") {
		t.Fatalf("unsafe mariadb inputs leaked into script:\n%s", my)
	}
	if !strings.Contains(my, "mysql <<'SKIFFSQL'") {
		t.Fatal("expected single-quoted heredoc for mariadb SQL")
	}
	if !strings.Contains(my, `IDENTIFIED BY 'abc$def\\''ghi'`) {
		t.Fatal("expected literal $, escaped backslash, and escaped quote in mariadb SQL")
	}
	if !strings.Contains(my, "chmod 600 /opt/skiff/data/mysql/info.json") {
		t.Fatal("expected chmod 600 on mysql info.json")
	}
}
