package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSecrets(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "key value assignment",
			input: "api_key=sk-live-abcdef1234567890",
			want:  "api_key=[REDACTED]",
		},
		{
			name:  "bearer token",
			input: "Authorization header: Bearer abcDEF012345.67~89",
			want:  "Authorization header: Bearer [REDACTED]",
		},
		{
			name:  "sk-style api key without assignment",
			input: "found key ghp-abcdefgh12345678 in output",
			want:  "found key [REDACTED KEY] in output",
		},
		{
			name:  "private key block",
			input: "before\n-----BEGIN RSA PRIVATE KEY-----\nMIIB...\n-----END RSA PRIVATE KEY-----\nafter",
			want:  "before\n[REDACTED PRIVATE KEY]\nafter",
		},
		{
			name:  "no secret shape",
			input: "plain observable text with no credentials",
			want:  "plain observable text with no credentials",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Secrets(tc.input); got != tc.want {
				t.Errorf("Secrets(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// The values below are generated shapes, not credentials. A failing case
// reports its name only, so a real value could never reach a test log.
func TestSecretsCoversCredentialShapes(t *testing.T) {
	body := strings.Repeat("a1B2", 9)
	phrase := "correct horse, battery; staple}"
	for name, tc := range map[string]struct{ input, secret string }{
		"classic token":          {"cloned with ghp_" + body, body},
		"oauth token":            {"gho_" + body + " in use", body},
		"user token":             {"x=ghu_" + body, body},
		"server token":           {"(ghs_" + body + ")", body},
		"server token segments":  {"ghs_123_" + body + "." + body + "." + body + ".", body},
		"refresh token":          {"ghr_" + body, body},
		"fine-grained token":     {"github_pat_" + body + "_" + body, body},
		"after underscore":       {"CI_ghp_" + body, body},
		"adjacent tokens":        {"ghp_" + body + " ghp_" + body, body},
		"json value":             {`{"password": "` + phrase + `", "user": "me"}`, "horse"},
		"json escaped quote":     {`{"secret":"a\"` + body + `"}`, body},
		"json compact":           {`{"api_key":"` + body + `"}`, body},
		"json number":            {`{"token": 1234567890}`, "1234567890"},
		"json in a json string":  {`{"body":"{\"password\":\"` + body + ` tail\"}"}`, body},
		"single quoted":          {"password: '" + phrase + "'", "horse"},
		"unterminated":           {`"password": "` + body + " " + body, body},
		"spaces around colon":    {"\"token\"  \t:\n  \"" + body + `"`, body},
		"environment variable":   {"AWS_SECRET_ACCESS_KEY=" + body, body},
		"basic authorization":    {"Authorization: Basic " + body + "==", body},
		"bearer authorization":   {"Authorization: Bearer " + body, body},
		"json authorization":     {`{"Authorization": "Basic ` + body + `"}`, body},
		"digest authorization":   {`Authorization: Digest username="me", response="` + body + `"`, body},
		"bare authorization":     {"authorization=" + body, body},
		"doubly escaped json":    {`{\\\"password\\\":\\\"` + body + `\\\"}`, body},
		"escaped single quote":   {`password=\'` + body + `\'`, body},
		"leading backslash":      {`password=\` + body, body},
		"windows account":        {`Authorization: \` + body, body},
		"open private key":       {"-----BEGIN PRIVATE KEY-----\n" + body, body},
		"negotiate, mixed space": {"authorization :\tNegotiate \t" + body, body},
		"after a quoted value":   {`password="x"&token=` + body, body},
		"after an escaped value": {`{"log":"password=\"x\"\ntoken=` + body + `"}`, body},
		"after a single quote":   {`password='x'token=` + body, body},
	} {
		t.Run(name, func(t *testing.T) {
			got := Secrets(tc.input)
			if strings.Contains(got, tc.secret) || !strings.Contains(got, "[REDACTED") {
				t.Fatal("the credential was not replaced")
			}
			if Secrets(got) != got {
				t.Error("a second pass changed the result")
			}
		})
	}
}

func TestSecretsKeepsOrdinaryText(t *testing.T) {
	for _, input := range []string{
		"ghp_ is the prefix GitHub uses", "ghp_short", "the graph_payload_builder_function_name symbol",
		"tokens per second: 41", "tokenizer: fast", "keyboard: us", "reset your password in settings",
		`{"user": "me", "count": 3}`, "github_pattern_matching_helper_function",
	} {
		if got := Secrets(input); got != input {
			t.Errorf("Secrets(%q) = %q, want it unchanged", input, got)
		}
	}
}

func TestSecretsKeepsJSONValid(t *testing.T) {
	got := Secrets(`{"password": "a, \"b\" }", "user": "me"}`)
	var decoded map[string]string
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("redacted JSON does not parse: %v", err)
	}
	if decoded["password"] != "[REDACTED]" || decoded["user"] != "me" {
		t.Errorf("decoded %q", decoded)
	}
}
