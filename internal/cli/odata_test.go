package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestODataCommandRegisteredInRoot(t *testing.T) {
	for _, path := range [][]string{
		{"odata"},
		{"odata", "list"},
		{"odata", "get"},
		{"odata", "create"},
		{"odata", "update"},
		{"odata", "delete"},
		{"odata", "post"},
		{"odata", "unpost"},
	} {
		cmd, _, err := rootCmd.Find(path)
		if err != nil || cmd == nil || cmd.Name() != path[len(path)-1] {
			t.Fatalf("команда %v не зарегистрирована в rootCmd: cmd=%v err=%v", path, cmd, err)
		}
	}
}

func TestODataCLIEndToEnd(t *testing.T) {
	const guid = "11111111-2222-3333-4444-555555555555"

	var lastMethod string
	var lastPath string
	var lastAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "Catalog_Контрагенты"):
			_, _ = w.Write([]byte(`{"value":[{"Ref_Key":"` + guid + `","Description":"ООО Ромашка"}]}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"Ref_Key":"` + guid + `","Description":"ООО Ромашка"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Post()"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Ref_Key":"` + guid + `","Number":"0001"}`))
		case r.Method == http.MethodPatch:
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			if dm, ok := m["DeletionMark"].(bool); ok && dm {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = w.Write([]byte(`{"Ref_Key":"` + guid + `","Description":"Обновлён"}`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	passFile := filepath.Join(t.TempDir(), "odata.pass")
	if err := os.WriteFile(passFile, []byte("secret-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		rootCmd.SetOut(&out)
		rootCmd.SetErr(&out)
		rootCmd.SetArgs(args)
		t.Cleanup(func() {
			rootCmd.SetArgs(nil)
			rootCmd.SetOut(nil)
			rootCmd.SetErr(nil)
		})
		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("rootCmd %v failed: %v (output: %s)", args, err, out.String())
		}
		return out.String()
	}

	baseArgs := []string{"odata", "--url", srv.URL + "/base/odata/standard.odata/", "--user", "1c", "--password-file", passFile}

	outList := runCLI(append(baseArgs, "list", "Catalog_Контрагенты", "--filter", "DeletionMark eq false", "--top", "5")...)
	if !strings.Contains(outList, "ООО Ромашка") || !strings.HasPrefix(lastAuth, "Basic ") {
		t.Fatalf("unexpected list output=%q auth=%q", outList, lastAuth)
	}

	outGet := runCLI(append(baseArgs, "get", "Catalog_Контрагенты", guid)...)
	if !strings.Contains(outGet, guid) {
		t.Fatalf("unexpected get output: %s", outGet)
	}

	outCreate := runCLI(append(baseArgs, "create", "Document_ПоступлениеТоваровУслуг", "--data", `{"Number":"0001"}`)...)
	if !strings.Contains(outCreate, "0001") {
		t.Fatalf("unexpected create output: %s", outCreate)
	}

	outPost := runCLI(append(baseArgs, "post", "Document_ПоступлениеТоваровУслуг", guid)...)
	if !strings.Contains(outPost, `"posted"`) || !strings.HasSuffix(lastPath, "/Post()") {
		t.Fatalf("unexpected post output=%q path=%q", outPost, lastPath)
	}

	outSoftDel := runCLI(append(baseArgs, "delete", "Catalog_Контрагенты", guid, "--soft")...)
	if !strings.Contains(outSoftDel, `"marked_for_deletion"`) || lastMethod != http.MethodPatch {
		t.Fatalf("unexpected soft delete output=%q method=%q", outSoftDel, lastMethod)
	}
}
