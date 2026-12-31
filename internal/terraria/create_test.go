package terraria

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCreationOptionsListPCAndMobileVersionsWithoutArchiveDownload(t *testing.T) {
	var catalogCalls, archiveCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/get/dedicated-servers-names" {
			archiveCalls.Add(1)
			http.Error(w, "archives must not be fetched for options", http.StatusInternalServerError)
			return
		}
		catalogCalls.Add(1)
		_ = json.NewEncoder(w).Encode([]string{"terraria-server-1462.zip", "terraria-server-1449.zip"})
	}))
	defer provider.Close()

	a := &Adapter{
		Client:        provider.Client(),
		CatalogURL:    provider.URL + "/api/get/dedicated-servers-names",
		AllowTestHTTP: true,
		OS:            "darwin",
		Arch:          "arm64",
	}

	pcRes, err := a.Handle(context.Background(), "create.options", json.RawMessage(`{"typeId":"terraria-pc"}`))
	if err != nil {
		t.Fatal(err)
	}
	pcVersions := pcRes.(map[string]any)["versions"].([]string)
	if len(pcVersions) != 1 || pcVersions[0] != "1.4.6.2" {
		t.Fatalf("unexpected PC versions: %#v", pcVersions)
	}

	mobRes, err := a.Handle(context.Background(), "create.options", json.RawMessage(`{"typeId":"terraria-mobile"}`))
	if err != nil {
		t.Fatal(err)
	}
	mobVersions := mobRes.(map[string]any)["versions"].([]string)
	if len(mobVersions) != 1 || mobVersions[0] != "1.4.4.9" {
		t.Fatalf("unexpected Mobile versions: %#v", mobVersions)
	}

	if catalogCalls.Load() != 2 || archiveCalls.Load() != 0 {
		t.Fatalf("expected 2 catalog calls and 0 archive calls, got %d/%d", catalogCalls.Load(), archiveCalls.Load())
	}
}

func TestCreationOptionsIncludeWikiVersionsAndFilterMobile(t *testing.T) {
	var wikiCalls, mobileHeadCalls, archiveGetCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/get/dedicated-servers-names":
			_ = json.NewEncoder(w).Encode([]string{"terraria-server-1462.zip", "terraria-server-1462.zip"})
		case "/wiki":
			wikiCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"parse": map[string]any{
					"externallinks": []string{
						"https://terraria.org/api/download/pc-dedicated-server/terraria-server-1462.zip",
						"https://terraria.org/api/download/pc-dedicated-server/terraria-server-146.zip",
						"https://terraria.org/api/download/pc-dedicated-server/terraria-server-1449.zip",
						"https://terraria.org/api/download/pc-dedicated-server/terraria-server-14481.zip",
						"https://terraria.org/api/download/pc-dedicated-server/terraria-server-144.zip",
						"https://terraria.org/extra/terraria-server-112.zip",
						"https://example.com/not-terraria",
					},
				},
			})
		case "/mobile/terraria-server-146.zip", "/mobile/terraria-server-1449.zip":
			if r.Method != http.MethodHead {
				archiveGetCalls.Add(1)
				http.Error(w, "unexpected GET", http.StatusInternalServerError)
				return
			}
			mobileHeadCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/mobile/terraria-server-14481.zip", "/mobile/terraria-server-144.zip":
			if r.Method != http.MethodHead {
				archiveGetCalls.Add(1)
				http.Error(w, "unexpected GET", http.StatusInternalServerError)
				return
			}
			mobileHeadCalls.Add(1)
			http.NotFound(w, r)
		default:
			archiveGetCalls.Add(1)
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
		}
	}))
	defer provider.Close()

	a := &Adapter{
		Client:             provider.Client(),
		CatalogURL:         provider.URL + "/api/get/dedicated-servers-names",
		WikiCatalogURL:     provider.URL + "/wiki",
		PCDownloadBase:     provider.URL + "/pc/",
		MobileDownloadBase: provider.URL + "/mobile/",
		AllowTestHTTP:      true,
		OS:                 osLinux,
		Arch:               archAMD64,
	}

	pcRes, err := a.Handle(context.Background(), "create.options", json.RawMessage(`{"typeId":"terraria-pc"}`))
	if err != nil {
		t.Fatal(err)
	}
	wantPC := []string{"1.4.6.2", "1.4.6", "1.4.4.9", "1.4.4.8.1", "1.4.4"}
	gotPC := pcRes.(map[string]any)["versions"].([]string)
	if !slices.Equal(gotPC, wantPC) {
		t.Fatalf("unexpected PC versions: got %v, want %v", gotPC, wantPC)
	}

	mobRes, err := a.Handle(context.Background(), "create.options", json.RawMessage(`{"typeId":"terraria-mobile"}`))
	if err != nil {
		t.Fatal(err)
	}
	wantMob := []string{"1.4.6.2", "1.4.6", "1.4.4.9"}
	gotMob := mobRes.(map[string]any)["versions"].([]string)
	if !slices.Equal(gotMob, wantMob) {
		t.Fatalf("unexpected Mobile versions: got %v, want %v", gotMob, wantMob)
	}

	// Second call should be served from cache without hitting wiki or probing mobile URLs again.
	pcCached, err := a.Handle(context.Background(), "create.options", json.RawMessage(`{"typeId":"terraria-pc"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pcCached.(map[string]any)["versions"].([]string), wantPC) {
		t.Fatalf("unexpected cached PC versions: %v", pcCached)
	}
	if wikiCalls.Load() != 2 || mobileHeadCalls.Load() != 4 || archiveGetCalls.Load() != 0 {
		t.Fatalf("unexpected request counts wiki=%d mobileHead=%d archiveGet=%d", wikiCalls.Load(), mobileHeadCalls.Load(), archiveGetCalls.Load())
	}
}

func TestCreationOptionsFallbackWhenWikiFails(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/get/dedicated-servers-names":
			_ = json.NewEncoder(w).Encode([]string{"terraria-server-1462.zip", "terraria-server-1461.zip"})
		case "/wiki":
			http.Error(w, "wiki unavailable", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()

	a := &Adapter{
		Client:         provider.Client(),
		CatalogURL:     provider.URL + "/api/get/dedicated-servers-names",
		WikiCatalogURL: provider.URL + "/wiki",
		AllowTestHTTP:  true,
		OS:             osLinux,
		Arch:           archAMD64,
	}
	res, err := a.Handle(context.Background(), "create.options", json.RawMessage(`{"typeId":"terraria-pc"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)["versions"].([]string)
	if !slices.Equal(got, []string{"1.4.6.2"}) {
		t.Fatalf("expected fallback to latest version, got %v", got)
	}
}

func TestCreationOptionsRejectInvalidCatalogAndWrongType(t *testing.T) {
	a := &Adapter{}
	if _, err := a.Handle(context.Background(), "create.options", json.RawMessage(`{"typeId":"minecraft-java"}`)); err == nil || err.Error() != "invalid creation type" {
		t.Fatalf("expected invalid creation type error, got %v", err)
	}

	for _, tc := range []struct {
		name      string
		status    int
		body      string
		typeID    string
		wantError string
	}{
		{name: "empty array", status: http.StatusOK, body: `[]`, typeID: TypePC, wantError: "Terraria server package unavailable"},
		{name: "missing mobile entry", status: http.StatusOK, body: `["terraria-server-1462.zip"]`, typeID: TypeMobile, wantError: "Terraria server package unavailable"},
		{name: "bad filename", status: http.StatusOK, body: `["../evil.zip","terraria-server-1462.zip"]`, typeID: TypePC, wantError: "invalid Terraria version catalog"},
		{name: "http 503", status: http.StatusServiceUnavailable, body: `unavailable`, typeID: TypePC, wantError: "provider HTTP 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer provider.Close()
			a := &Adapter{
				Client:        provider.Client(),
				CatalogURL:    provider.URL + "/api/get/dedicated-servers-names",
				AllowTestHTTP: true,
			}
			_, err := a.Handle(context.Background(), "create.options", json.RawMessage(`{"typeId":"`+tc.typeID+`"}`))
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected %q, got %v", tc.wantError, err)
			}
		})
	}
}

func TestCreationHTMLExercisesDraftLifecycle(t *testing.T) {
	for _, html := range [][]byte{CreationHTMLPC, CreationHTMLMobile} {
		for _, token := range []string{"naviserver:init", "naviserver:ready", "naviserver:draft", "create.options", "No compatible Terraria versions", "ticket!==generation", "naviserver:busy"} {
			if !strings.Contains(string(html), token) {
				t.Fatalf("missing creation UI safeguard %q", token)
			}
		}
		for _, color := range []string{"#111", "#fff", "#000", "background:"} {
			if strings.Contains(strings.ToLower(string(html)), color) {
				t.Fatalf("creation UI hardcodes base styling %q", color)
			}
		}
	}

	runtimePath, err := exec.LookPath("node")
	if err != nil {
		runtimePath, err = exec.LookPath("bun")
		if err != nil {
			t.Skip("Node and Bun unavailable: embedded HTML behavior fixture not executed")
		}
	}
	for _, tc := range []struct {
		name string
		html []byte
		want string
	}{
		{name: "pc", html: CreationHTMLPC, want: TypePC},
		{name: "mobile", html: CreationHTMLMobile, want: TypeMobile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			htmlPath := filepath.Join(t.TempDir(), "create.html")
			if err := os.WriteFile(htmlPath, tc.html, 0644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(runtimePath, "create_test.cjs", htmlPath, tc.want)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("embedded HTML behavior failed: %v\n%s", err, output)
			}
		})
	}
}
