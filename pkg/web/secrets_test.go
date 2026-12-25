package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"warreth.dev/gphotos2immich/pkg/config"
)

const configWithSecrets = `{"apiURL":"http://i/api","APIKEY":"main-secret","custom":12345678901234567890,
	"accounts":[{"id":"a","immichUserId":"u1","immichApiKey":"account-secret"},{"id":"b","immichUserId":"u2"}],
	"notifications":{"ntfy":{"enabled":true,"url":"https://ntfy.sh","topic":"t","token":"ntfy-secret"}},
	"googlePhotos":[]}`

func getConfigBody(t *testing.T, s *Server) string {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleConfig(w, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/config = %d: %s", w.Code, w.Body)
	}
	return w.Body.String()
}

func TestGetConfigNeverReturnsStoredSecrets(t *testing.T) {
	s := NewServer(writeLibraryConfig(t, configWithSecrets))
	body := getConfigBody(t, s)
	if strings.Contains(body, "-secret") {
		t.Fatalf("a stored secret was sent to the browser: %s", body)
	}
	if got := strings.Count(body, storedSecret); got != 3 {
		t.Fatalf("placeholders = %d, want one per stored secret: %s", got, body)
	}
	if !strings.Contains(body, "12345678901234567890") {
		t.Fatalf("other values must arrive unchanged: %s", body)
	}
}

func TestGetConfigDoesNotEchoADamagedFile(t *testing.T) {
	s := NewServer(writeLibraryConfig(t, `{"apiKey":"main-secret",`))
	w := httptest.NewRecorder()
	s.handleConfig(w, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "main-secret") {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
}

// The page posts back what it was given, so a round trip must change nothing.
func TestSavingTheMaskedConfigKeepsStoredSecrets(t *testing.T) {
	path := writeLibraryConfig(t, configWithSecrets)
	s := NewServer(path)
	w := httptest.NewRecorder()
	s.handleConfig(w, httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(getConfigBody(t, s))))
	if w.Code != http.StatusOK {
		t.Fatalf("POST = %d: %s", w.Code, w.Body)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), storedSecret) {
		t.Fatalf("the placeholder was saved as a key: %s", saved)
	}
	var cfg config.Config
	if err := json.Unmarshal(saved, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Accounts[0].ImmichAPIKey != "account-secret" || cfg.Accounts[1].ImmichAPIKey != "" ||
		cfg.Notifications.Ntfy.Token != "ntfy-secret" {
		t.Fatalf("stored secrets changed: %s", saved)
	}
}

func TestSaveConfigStillAcceptsANewToken(t *testing.T) {
	path := writeLibraryConfig(t, configWithSecrets)
	s := NewServer(path)
	w := httptest.NewRecorder()
	s.handleConfig(w, httptest.NewRequest(http.MethodPost, "/api/config",
		strings.NewReader(`{"notifications":{"ntfy":{"enabled":true,"url":"https://ntfy.sh","topic":"t","token":"replaced"}}}`)))
	saved, _ := os.ReadFile(path)
	if w.Code != http.StatusOK || !strings.Contains(string(saved), `"replaced"`) || !strings.Contains(string(saved), "account-secret") {
		t.Fatalf("got %d: %s", w.Code, saved)
	}
}

func TestAccountsResponseMasksKeys(t *testing.T) {
	path := writeLibraryConfig(t, configWithSecrets)
	raw, err := json.Marshal(accountsResponse(t.Context(), nil, path))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "-secret") || !strings.Contains(string(raw), storedSecret) {
		t.Fatalf("accounts response: %s", raw)
	}
}

func TestConnectionTestUsesTheStoredKey(t *testing.T) {
	var gotKey string
	immichServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"u1","name":"Lotte"}`))
	}))
	defer immichServer.Close()
	s := NewServer(writeLibraryConfig(t, configWithSecrets))
	for body, want := range map[string]string{
		`{"apiURL":"` + immichServer.URL + `","apiKey":"` + storedSecret + `","accountId":"a"}`: "account-secret",
		`{"apiURL":"` + immichServer.URL + `","apiKey":"typed"}`:                                "typed",
	} {
		w := httptest.NewRecorder()
		s.handleTestConnection(w, httptest.NewRequest(http.MethodPost, "/api/test-connection", strings.NewReader(body)))
		if w.Code != http.StatusOK || gotKey != want {
			t.Errorf("%s: got %d with key %q, want %q", body, w.Code, gotKey, want)
		}
	}
	w := httptest.NewRecorder()
	s.handleTestConnection(w, httptest.NewRequest(http.MethodPost, "/api/test-connection",
		strings.NewReader(`{"apiURL":"`+immichServer.URL+`","apiKey":"`+storedSecret+`","accountId":"b"}`)))
	if w.Code != http.StatusBadRequest {
		t.Errorf("an account without a key: got %d, want 400", w.Code)
	}
}
