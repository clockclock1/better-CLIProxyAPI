package deepai

import (
	"strings"
	"testing"
)

func TestGeneratePKCE(t *testing.T) {
	pkce, err := GeneratePKCE()
	if err != nil {
		t.Fatal(err)
	}
	if pkce.Verifier == "" || pkce.Challenge == "" {
		t.Fatalf("empty pkce: %+v", pkce)
	}
	if pkce.Verifier == pkce.Challenge {
		t.Fatal("verifier must differ from challenge")
	}
}

func TestBuildAuthURL(t *testing.T) {
	url := BuildAuthURL("", 12345, "state-1", "challenge-1")
	if !strings.HasPrefix(url, "https://api.deepai.org/deepai_code/desktop_auth/?") {
		t.Fatalf("unexpected url: %s", url)
	}
	for _, want := range []string{"state=state-1", "port=12345", "code_challenge=challenge-1", "code_challenge_method=S256"} {
		if !strings.Contains(url, want) {
			t.Fatalf("url missing %q: %s", want, url)
		}
	}
}

func TestModelBase(t *testing.T) {
	if got := ModelBase("https://api2.deepai.org/"); got != "https://api2.deepai.org/deepai_code" {
		t.Fatalf("ModelBase = %q", got)
	}
}

func TestCreateAuthRecord(t *testing.T) {
	rec, err := CreateAuthRecord(&ExchangeResult{
		APIKey:    "test-key",
		Username:  "alice",
		AccountID: "acc-1",
		IsPro:     true,
	}, "https://api2.deepai.org")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Provider != "deepai" {
		t.Fatalf("provider = %q", rec.Provider)
	}
	if rec.Metadata["api_key"] != "test-key" {
		t.Fatalf("metadata api_key = %v", rec.Metadata["api_key"])
	}
	if !strings.HasPrefix(rec.FileName, "deepai-") {
		t.Fatalf("filename = %q", rec.FileName)
	}
}
