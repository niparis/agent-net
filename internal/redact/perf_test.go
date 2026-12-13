package redact

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

// secretsReference is the original Secrets implementation. Keep it here so
// optimizations can be checked against the exact historical output.
func secretsReference(s string) string {
	if s == "" {
		return s
	}
	s = privateKey.ReplaceAllString(s, Mask)
	s = authHeader.ReplaceAllString(s, "${1}"+Mask)
	s = bearer.ReplaceAllString(s, "${1}"+Mask)
	s = urlCreds.ReplaceAllString(s, "${1}"+Mask+"${3}")
	s = keyValue.ReplaceAllString(s, "${1}"+Mask)
	s = strings.TrimPrefix(secretFlag.ReplaceAllString(" "+s, "${1}${2}"+Mask), " ")
	for _, pattern := range tokenPatterns {
		s = pattern.re.ReplaceAllString(s, Mask)
	}
	return s
}

func TestSecretsMatchesReference(t *testing.T) {
	inputs := []string{
		"use sk-abcdefghijklmnopqrstuvwxyz123456 now",
		"key sk-ant-api03-AbCdEfGhIjKlMnOpQrStUvWxYz_0123456789-abc",
		"git push https with ghp_0123456789abcdefghijklmnopqrstuvwxyz",
		"github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz",
		"AWS id AKIAIOSFODNN7EXAMPLE here",
		"xoxb-1234567890-abcdefghij",
		"curl -H 'Authorization: Bearer abc123def456ghi789' https://x",
		"send bearer zzzzzzzzzzzzzzzz1234",
		"token=0123456789abcdef0123456789abcdef01234567",
		"key=abcdef1234567890abcdef",
		"auth=None",
		"api_key=QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo=",
		"OPENAI_API_KEY=hunter2hunter2 node app.js",
		`{"password": "correct horse battery"}`,
		"secret: s3cr3tvalue",
		"mysql --password=topsecret123 -h db",
		"git clone https://bob:hunter22@example.com/r.git",
		"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dBjftJeZ4CVPmB92K27uhbUJU1p1r_wW1gFWFOEjXk",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
		"Authorization: Basic dXNlcjpwYXNz",
		"go test ./... -race",
		"max_tokens: 4096",
		"the skill is sk-short",
		"npm install --save-dev typescript",
		"ls -la /home/user/code",
		"tokenizer.encode(text)",
		"",
		"api_key=plainvalue123",
		"apiKey=plainvalue123",
		"API-KEY=plainvalue123",
		"secret_key=plainvalue123",
		"private_key=plainvalue123",
		"access_key=plainvalue123",
		"ssh_key=plainvalue123",
		"MY_APP_KEY=plainvalue123",
		"signing.key=plainvalue123",
		"secret=plainvalue123",
		"token=plainvalue123",
		"password=plainvalue123",
		"credentials=plainvalue123",
		"SERVICE_AUTH=plainvalue123",
		"- [What lands on disk: state the contract](#what-lands-on-disk-state-the-contract)",
		"task-assignment-and-routing-rules",
		"risk-assessment-for-the-quarter",
		"a desk-booking-system-for-teams",
		"OPENAI_API_KEY=sk-abcdefghijklmnopqrstuvwx",
		"sk-proj-abcdefghijklmnop1234",
		"key: sk-ant-api03-abcdefghijklmnopqrst",
		"sk-abcdefghijklmnopqrstuvwx",
		" sk-abcdefghijklmnopqrstuvwx",
		`"sk-abcdefghijklmnopqrstuvwx`,
		"=sk-abcdefghijklmnopqrstuvwx",
		"(sk-abcdefghijklmnopqrstuvwx",
		"deploy --token abc123secret --env prod --password=hunter2",
		"run " + strings.Repeat("x", 200),
		"echo\x1b[31m hi\x00there\nnext",
		"héllo wörld",
		"Set the admin token.\nScope: nodes. Destination: ops.\nValue: ghp_abcdefghijklmnopqrstuvwxyz0123456789 and sk-abcdefghijklmnopqrstuvwxyz1234.",
		"token: nodes",
		"password: Xk9r2fLm8Qz4vBn7",
		leadRouteLine,
		"WHERE key='cto_session'",
		"token := req.Token",
		"auth: true",
		`key: "session"`,
		`secret = os.Getenv("X")`,
		`token = os.Getenv("OPENAI_API_TOKEN_2")`,
		"password: ${DB_PASSWORD}",
		`token: "{{ .Token }}"`,
		`api_key: "<your-api-key-here>"`,
		"secret = config.Secrets.DatabasePassword2",
		"token: cto_session_v2_handler",
		"token: &tokenDefaultValue2",
		"PWD=/tmp/agent-net-difficulty-opencode-9f8e7d6c5b4a",
		"token: ~/config/session-token-v2-cache",
		`secret = "value-that-must-never-move-773"`,
		`token: "userV2SessionTokenHandler"`,
		"secret: MY_APP_API_KEY_2",
		`key: "xxxxxxxxxxxxxxxxxxxxxxxx"`,
		`password: "CHANGE_ME_TO_A_LONG_VALUE"`,
		`key: "a1a1a1a1a1a1a1a1a1"`,
		"authorization := r.Header.Get(\"Authorization\")",
		`req.Header.Set("Authorization", "Bearer "+tok)`,
		"The bearer token is sent in the header.",
		"key = \"AKIAIOSFODNN7EXAMPLE\"",
		"api_key=sk-Qx7mP2vK9wL4tR8zN3bV6cD1",
		`token = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"`,
		"-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjE=\n-----END OPENSSH PRIVATE KEY-----",
		`password: "hunter2-Qx7mP2vK9wL4tR8z"`,
		`password: "hunter2-long-random-Xy8kQ2vL9mZ4pR7tW"`,
		`const token = "Qx7mP2vK9wL4tR8zN3bV"`,
		"secret: 9f8e7d6c5b4a3210fedcba9876543210",
		`{"api_key": "Qx7mP2vK9wL4tR8zN3bV"}`,
		"OPENAI_API_KEY=Qx7mP2vK9wL4tR8zN3bV node app.js",
		"mysql --password=Qx7mP2vK9wL4tR8z -h db",
		"git clone https://bob:Qx7mP2vK9wL4tR8z@example.com/r.git",
		"curl -H 'Authorization: Bearer Qx7mP2vK9wL4tR8z' https://x",
		`password: "Tr0ub4dor&3xKcd7!"`,
		`token: "eyJhbGciOiJIUzI1NiJ9"`,
		`api_key: "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo="`,
		`secret: "abcdef_0123456789abcdef"`,
	}

	// Exercise case variants, boundaries, multiline input, and combinations of
	// every recognized token family in varied surrounding text.
	examples := []string{
		"sk-abcdefghijklmnopqrstuvwxyz123456",
		"ghp_0123456789abcdefghijklmnop",
		"github_pat_0123456789abcdefghijklmnop",
		"AKIAIOSFODNN7EXAMPLE",
		"xoxb-1234567890-abcdefghij",
		"AIza12345678901234567890123456789012345",
		"glpat-0123456789abcdefghijklmnop",
		"eyJabcdefgh.abcdefgh.abcdefgh",
		"-----BEGIN RSA PRIVATE KEY-----\nbody\n-----END RSA PRIVATE KEY-----",
		"authorization: bearer value12345678",
		"authorızation: value12345678",
		"bearer value12345678",
		"https://user:password@example.com",
		"api_key=value12345678",
		"--token=value12345678",
	}
	for _, example := range examples {
		inputs = append(inputs,
			example,
			"prefix "+example+" suffix",
			strings.ToUpper(example),
			"before\n"+example+"\nafter",
		)
	}

	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 256; i++ {
		var b strings.Builder
		for j := 0; j < 5; j++ {
			if rng.Intn(3) == 0 {
				b.WriteString(examples[rng.Intn(len(examples))])
			} else {
				b.WriteString(randomText(rng, 64))
			}
			b.WriteByte(' ')
		}
		inputs = append(inputs, b.String())
	}

	for i, in := range inputs {
		want := secretsReference(in)
		if got := Secrets(in); got != want {
			t.Errorf("corpus input %d differs:\n got: %q\nwant: %q", i, got, want)
		}
	}
}

func TestTokenPatternPrefixesAreLiteralMatchStarts(t *testing.T) {
	examples := map[string]string{
		"sk-":         "sk-abcdefghijklmnop",
		"ghp_":        "ghp_01234567890123456789",
		"gho_":        "gho_01234567890123456789",
		"ghu_":        "ghu_01234567890123456789",
		"ghs_":        "ghs_01234567890123456789",
		"ghr_":        "ghr_01234567890123456789",
		"github_pat_": "github_pat_01234567890123456789",
		"AKIA":        "AKIA" + strings.Repeat("A", 16),
		"ASIA":        "ASIA" + strings.Repeat("A", 16),
		"AGPA":        "AGPA" + strings.Repeat("A", 16),
		"AIDA":        "AIDA" + strings.Repeat("A", 16),
		"AROA":        "AROA" + strings.Repeat("A", 16),
		"xox":         "xoxb-1234567890",
		"AIza":        "AIza" + strings.Repeat("A", 35),
		"glpat-":      "glpat-01234567890123456789",
		"eyJ":         "eyJabcdefgh.abcdefgh.abcdefgh",
	}
	for i, pattern := range tokenPatterns {
		if len(pattern.prefixes) == 0 {
			t.Errorf("token pattern %d has no prefilter prefixes", i)
			continue
		}
		for _, prefix := range pattern.prefixes {
			example, ok := examples[prefix]
			if !ok {
				t.Errorf("token pattern %d prefix %q has no matching example", i, prefix)
				continue
			}
			loc := pattern.re.FindStringIndex(example)
			if loc == nil || loc[0] != 0 || !strings.HasPrefix(example[loc[0]:loc[1]], prefix) {
				t.Errorf("token pattern %d prefix %q is not a literal start of a match in %q", i, prefix, example)
			}
		}
	}
}

func TestTokenPatternWithoutPrefixesAlwaysRuns(t *testing.T) {
	pattern := tokenPattern{re: regexp.MustCompile(`secret-[a-z]+`)}
	if !tokenPatternMayMatch("secret-value", pattern) {
		t.Fatal("a token pattern without prefixes must not be skipped")
	}
}

func randomText(rng *rand.Rand, n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 _-=:./\n"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rng.Intn(len(alphabet))]
	}
	return string(b)
}

func BenchmarkSecrets(b *testing.B) {
	benchmarkSecrets(b, Secrets)
}

func BenchmarkSecretsReference(b *testing.B) {
	benchmarkSecrets(b, secretsReference)
}

func benchmarkSecrets(b *testing.B, redact func(string) string) {
	base := strings.Repeat("ordinary transcript text with no credentials or key material. ", 4096)
	base = base[:128*1024]
	withSecrets := base[:len(base)/2] + " sk-abcdefghijklmnopqrstuvwxyz123456 " + base[len(base)/2:]
	withSecrets = withSecrets[:128*1024]
	for _, tc := range []struct {
		name string
		text string
	}{
		{name: "128KiB/no_secrets", text: base},
		{name: "128KiB/with_secrets", text: withSecrets},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(tc.text)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = redact(tc.text)
			}
		})
	}
}
