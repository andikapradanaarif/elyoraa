package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRedactSecrets(t *testing.T) {
	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA7\n-----END RSA PRIVATE KEY-----"
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJVadQssw5c"

	cases := []struct {
		name, in, secret string
	}{
		{"pem", "leak: " + pem, "MIIEpAIBAAKCAQEA7"},
		{"truncated pem", "leak: -----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA7", "MIIEpAIBAAKCAQEA7"},
		{"pat", "token ghp_abcdefghijklmnopqrstuvwxyz123456 here", "ghp_abcdefghijklmnopqrstuvwxyz123456"},
		{"fine-grained pat", "github_pat_11AAAAAA0abcdefghijklmnopqrstuvwxyzABCDEFG", "github_pat_11AAAAAA0abcdefghijklmnopqrstuvwxyzABCDEFG"},
		{"slack", "xoxb-1234567890123-abcdefghijkl", "xoxb-1234567890123-abcdefghijkl"},
		{"aws long-lived", "AKIAIOSFODNN7EXAMPLE", "AKIAIOSFODNN7EXAMPLE"},
		{"aws temporary", "ASIAIOSFODNN7EXAMPLE", "ASIAIOSFODNN7EXAMPLE"},
		{"openai project", "sk-proj-abcdefghijklmnopqrstuvwxyz123456", "sk-proj-abcdefghijklmnopqrstuvwxyz123456"},
		{"openai standard", "sk-abcdefghijklmnopqrstuvwxyz123456", "sk-abcdefghijklmnopqrstuvwxyz123456"},
		{"openrouter", "sk-or-v1-abcdefghijklmnopqrstuvwxyz123456", "sk-or-v1-abcdefghijklmnopqrstuvwxyz123456"},
		{"google", "AIzaabcdefghijklmnopqrstuvwxyz123456", "AIzaabcdefghijklmnopqrstuvwxyz123456"},
		{"mem0", "m0-abcdefghijklmnopqrstuvwxyz", "m0-abcdefghijklmnopqrstuvwxyz"},
		{"toml creds", `access_token = "deadbeefcafe123456"`, "deadbeefcafe123456"},
		{"json token", `{"access_token":"deadbeefcafe123456"}`, "deadbeefcafe123456"},
		{"yaml password", `password: "deadbeefcafe123456"`, "deadbeefcafe123456"},
		{"yaml access token", `access_token: deadbeefcafe123456`, "deadbeefcafe123456"},
		{"bearer", `Authorization: Bearer deadbeefcafe123456`, "deadbeefcafe123456"},
		{"basic", `Authorization: Basic dXNlcjpwYXNz`, "dXNlcjpwYXNz"},
		{"jwt", jwt, jwt},
		{"database url", "postgres://elyoraa:secretpass@db:5432/elyoraa", "postgres://elyoraa:secretpass@"},
		{"empty-user redis url", "redis://:secretpass@cache/0", "redis://:secretpass@"},
		{"webhook env secret", `GITHUB_WEBHOOK_SECRET="deadbeefcafe123456"`, "deadbeefcafe123456"},
		{"admin env token", `ADMIN_TOKEN="deadbeefcafe123456"`, "deadbeefcafe123456"},
		{"openai env key", `OPENAI_API_KEY="deadbeefcafe123456"`, "deadbeefcafe123456"},
		{"aws env secret key", `AWS_SECRET_ACCESS_KEY="deadbeefcafe123456"`, "deadbeefcafe123456"},
		{"db env password", `DB_PASSWORD="deadbeefcafe123456"`, "deadbeefcafe123456"},
		{"unquoted password", `password=deadbeefcafe123456`, "deadbeefcafe123456"},
		{"unquoted secret", `secret: deadbeefcafe123456`, "deadbeefcafe123456"},
		{"lowercase webhook secret", `webhook_secret: "deadbeef123456"`, "deadbeef123456"},
		{"lowercase db password", `db_password: "deadbeef123456"`, "deadbeef123456"},
		{"lowercase openai api key", `openai_api_key="deadbeef123456"`, "deadbeef123456"},
		{"pgp private key", "-----BEGIN PGP PRIVATE KEY BLOCK-----\nabcdefabcdef\n-----END PGP PRIVATE KEY BLOCK-----", "abcdefabcdef"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := redactSecrets(tc.in)
			if !strings.Contains(out, "[redacted]") {
				t.Fatalf("redactSecrets(%q) = %q, want marker", tc.in, out)
			}
			if strings.Contains(out, tc.secret) {
				t.Fatalf("output still contains secret material %q: %q", tc.secret, out)
			}
		})
	}
}

func TestRedactSecrets_Passthrough(t *testing.T) {
	for _, in := range []string{
		"LGTM — minor nit on the session timeout handling in auth/session.go.",
		"use sk-ant matcher, not sk-",
		"Note on token: validation skips empty input",
		"password: req.body.password",
		`secret = os.Getenv("X")`,
		`api_key = os.Getenv("X")`,
		`private_key = config.PrivateKey`,
		`access_token: validation`,
		"use disk-something-very-long-identifier here",
		"use asm0-abcdefghijklmnopqrstuvwxyz here",
		"use xAIzaabcdefghijklmnopqrstuvwxyz123456 here",
		"use xeyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJVadQssw5c here",
		"xaccess_token: deadbeefcafe123456",
		`mytoken: "deadbeefcafe123456"`,
	} {
		if out := redactSecrets(in); out != in {
			t.Fatalf("ordinary text must pass through: %q became %q", in, out)
		}
	}
}

func TestRedactSecretsTruncatedPEMPreservesTrailingText(t *testing.T) {
	in := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA7\nordinary prose remains\n<!-- elyoraa-size-v1 false 1 1 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef -->\n<!-- elyoraa-in-progress -->\n<!-- elyoraa-issue:123 -->"
	out := redactSecrets(in)
	if strings.Contains(out, "MIIEpAIBAAKCAQEA7") {
		t.Fatalf("private-key material survived redaction: %q", out)
	}
	for _, preserved := range []string{"ordinary prose remains", "elyoraa-size-v1", "elyoraa-in-progress", "elyoraa-issue:123"} {
		if !strings.Contains(out, preserved) {
			t.Fatalf("truncated PEM redaction removed %q: %q", preserved, out)
		}
	}

	encrypted := "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,0123456789ABCDEF\n\nMIIE\ntrailing prose"
	out = redactSecrets(encrypted)
	if strings.Contains(out, "MIIE\n") || !strings.Contains(out, "trailing prose") {
		t.Fatalf("encrypted truncated PEM redaction incorrect: %q", out)
	}
}

func TestCreateIssueRedactsLabels(t *testing.T) {
	var request struct {
		Labels []string `json:"labels"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		switch p {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/issues":
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode issue request: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"number":3,"html_url":"https://example.invalid/issues/3"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newEnterpriseTestClient(t, srv.URL)
	secretLabel := "sk-abcdefghijklmnopqrstuvwxyz123456"
	labels := []string{secretLabel, "bug"}
	issue, err := c.CreateIssue(t.Context(), 1, "o", "r", "title", "body", labels)
	if err != nil {
		t.Fatal(err)
	}
	if issue.Number != 3 {
		t.Fatalf("issue number = %d", issue.Number)
	}
	if len(request.Labels) != 2 || request.Labels[0] != "[redacted]" || request.Labels[1] != "bug" {
		t.Fatalf("labels were not redacted: %+v", request.Labels)
	}
	if labels[0] != secretLabel {
		t.Fatal("CreateIssue mutated the caller's labels slice")
	}
}
