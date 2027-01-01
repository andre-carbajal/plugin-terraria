package terraria

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	sdk "github.com/andre-carbajal/naviserver-plugin-sdk"
)

func call(t *testing.T, a *Adapter, m string, c sdk.ServerContext) (any, error) {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return a.Handle(context.Background(), m, b)
}

func archiveFixture(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for k, v := range entries {
		w, err := z.Create(k)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func terrariaServerArchiveEntries(prefix string) map[string]string {
	return map[string]string{
		prefix + "/Linux/TerrariaServer.bin.x86_64":                               "linux-bin",
		prefix + "/Linux/TerrariaServer":                                          "#!/bin/bash\n",
		prefix + "/Linux/mscorlib.dll":                                            "dll",
		prefix + "/Windows/TerrariaServer.exe":                                    "win-exe",
		prefix + "/Windows/serverconfig.txt":                                      "# default\n",
		prefix + "/Mac/Terraria Server.app/Contents/MacOS/TerrariaServer":         "#!/bin/bash\n",
		prefix + "/Mac/Terraria Server.app/Contents/MacOS/TerrariaServer.bin.osx": "mac-bin",
	}
}

func fixture(t *testing.T, pcArchive, mobileArchive []byte, pcName, mobileName string) (*Adapter, *int) {
	t.Helper()
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch r.URL.Path {
		case "/api/get/dedicated-servers-names":
			_ = json.NewEncoder(w).Encode([]string{pcName, mobileName})
		case "/pc/" + pcName:
			_, _ = w.Write(pcArchive)
		case "/mobile/" + mobileName:
			_, _ = w.Write(mobileArchive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return &Adapter{
		Client:             server.Client(),
		CatalogURL:         server.URL + "/api/get/dedicated-servers-names",
		PCDownloadBase:     server.URL + "/pc/",
		MobileDownloadBase: server.URL + "/mobile/",
		OS:                 osLinux,
		Arch:               archAMD64,
		AllowTestHTTP:      true,
	}, &requests
}

func TestManifestIsValid(t *testing.T) {
	m := Manifest()
	if err := sdk.ValidateManifest(m); err != nil {
		t.Fatalf("manifest invalid: %v", err)
	}
	for _, st := range m.Types {
		ipSchema, ok := st.Configuration.Properties[keyIP]
		if !ok {
			t.Fatalf("server type %s missing %s schema", st.ID, keyIP)
		}
		if ipSchema.Title != "Bind IP Address" || strings.TrimSpace(ipSchema.Description) == "" {
			t.Fatalf("server type %s %s schema missing metadata: %+v", st.ID, keyIP, ipSchema)
		}
	}
}

func TestUnsupportedHostBeforeNetwork(t *testing.T) {
	a, n := fixture(t, archiveFixture(t, terrariaServerArchiveEntries("1462")), archiveFixture(t, terrariaServerArchiveEntries("1449")), "terraria-server-1462.zip", "terraria-server-1449.zip")
	a.Arch = "arm64"
	_, err := call(t, a, "provision.install", sdk.ServerContext{TypeID: TypePC, Directory: t.TempDir()})
	if err == nil || *n != 0 {
		t.Fatalf("expected error before network, err=%v requests=%d", err, *n)
	}
	var rpcErr *sdk.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != sdk.RPCCodeUnsupportedHost {
		t.Fatalf("expected RPCCodeUnsupportedHost, got %#v", err)
	}
}

func TestInstallPCAndMobileAcrossPlatforms(t *testing.T) {
	pcArchive := archiveFixture(t, terrariaServerArchiveEntries("1462"))
	mobileArchive := archiveFixture(t, terrariaServerArchiveEntries("1449"))

	for _, tc := range []struct {
		name    string
		typeID  string
		osName  string
		wantVer string
		wantBin string
		wantEnv string
	}{
		{name: "pc-linux", typeID: TypePC, osName: osLinux, wantVer: "1.4.6.2", wantBin: "TerrariaServer.bin.x86_64", wantEnv: "all"},
		{name: "mobile-windows", typeID: TypeMobile, osName: osWindows, wantVer: "1.4.4.9", wantBin: "TerrariaServer.exe"},
		{name: "mobile-darwin", typeID: TypeMobile, osName: osDarwin, wantVer: "1.4.4.9", wantBin: filepath.Join("Terraria Server.app", "Contents", "MacOS", "TerrariaServer")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := fixture(t, pcArchive, mobileArchive, "terraria-server-1462.zip", "terraria-server-1449.zip")
			a.OS = tc.osName

			dir := filepath.Join(t.TempDir(), "srv")
			res, err := call(t, a, "provision.install", sdk.ServerContext{
				TypeID:    tc.typeID,
				Directory: dir,
				Version:   tc.wantVer,
				Port:      7778,
				Configuration: map[string]any{
					"worldname": "Adventure",
					"password":  "secret123",
				},
			})
			if err != nil {
				t.Fatalf("install failed: %v", err)
			}
			prov := res.(sdk.ProvisionResult)
			if prov.Version != tc.wantVer {
				t.Fatalf("expected version %q, got %q", tc.wantVer, prov.Version)
			}
			if _, err := os.Stat(filepath.Join(dir, tc.wantBin)); err != nil {
				t.Fatalf("expected binary %s: %v", tc.wantBin, err)
			}
			cfgBytes, err := os.ReadFile(filepath.Join(dir, serverConfigFile))
			if err != nil {
				t.Fatal(err)
			}
			cfgText := string(cfgBytes)
			for _, wantLine := range []string{
				"port=7778",
				"worldname=Adventure",
				"password=secret123",
				"world=" + filepath.Join(dir, "worlds", "Adventure.wld"),
				"worldpath=" + filepath.Join(dir, "worlds"),
				"banlist=" + filepath.Join(dir, "banlist.txt"),
			} {
				if !strings.Contains(cfgText, wantLine) {
					t.Fatalf("serverconfig.txt missing %q:\n%s", wantLine, cfgText)
				}
			}

			planRes, err := call(t, a, "execution.plan", sdk.ServerContext{
				TypeID:        tc.typeID,
				Directory:     dir,
				Version:       tc.wantVer,
				Port:          7778,
				Configuration: prov.Configuration,
			})
			if err != nil {
				t.Fatalf("execution.plan failed: %v", err)
			}
			plan := planRes.(sdk.ExecutionPlan)
			if plan.Executable != filepath.Join(dir, tc.wantBin) {
				t.Fatalf("unexpected executable: %q", plan.Executable)
			}
			if plan.Stop.Command != "exit" {
				t.Fatalf("unexpected stop command: %q", plan.Stop.Command)
			}
			if tc.wantEnv != "" && plan.Env["MONO_IOMAP"] != tc.wantEnv {
				t.Fatalf("expected MONO_IOMAP=%q, got %#v", tc.wantEnv, plan.Env)
			}
			if len(plan.Endpoints) != 1 || plan.Endpoints[0].Protocol != "tcp" || plan.Endpoints[0].Port != 7778 {
				t.Fatalf("unexpected endpoints: %#v", plan.Endpoints)
			}
		})
	}
}

func TestUpdatePreservesWorldsAndConfig(t *testing.T) {
	v1 := archiveFixture(t, map[string]string{
		"1461/Linux/TerrariaServer.bin.x86_64": "v1-bin",
	})
	v2 := archiveFixture(t, map[string]string{
		"1462/Linux/TerrariaServer.bin.x86_64": "v2-bin",
	})
	a, _ := fixture(t, v1, v1, "terraria-server-1461.zip", "terraria-server-1461.zip")
	dir := filepath.Join(t.TempDir(), "srv")
	if _, err := call(t, a, "provision.install", sdk.ServerContext{
		TypeID:    TypePC,
		Directory: dir,
		Version:   "1.4.6.1",
	}); err != nil {
		t.Fatal(err)
	}
	worldPath := filepath.Join(dir, worldsDirName, "TerrariaWorld.wld")
	if err := os.WriteFile(worldPath, []byte("world-save-data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, banListFile), []byte("badplayer\n"), 0644); err != nil {
		t.Fatal(err)
	}

	a2, _ := fixture(t, v2, v2, "terraria-server-1462.zip", "terraria-server-1462.zip")
	res, err := call(t, a2, "provision.update", sdk.ServerContext{
		TypeID:    TypePC,
		Directory: dir,
		Version:   "1.4.6.2",
	})
	if err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if res.(sdk.ProvisionResult).Version != "1.4.6.2" {
		t.Fatalf("unexpected updated version: %#v", res)
	}
	binData, err := os.ReadFile(filepath.Join(dir, "TerrariaServer.bin.x86_64"))
	if err != nil || string(binData) != "v2-bin" {
		t.Fatalf("binary was not updated: %q %v", binData, err)
	}
	wData, err := os.ReadFile(worldPath)
	if err != nil || string(wData) != "world-save-data" {
		t.Fatalf("world data lost on update: %q %v", wData, err)
	}
	bData, err := os.ReadFile(filepath.Join(dir, banListFile))
	if err != nil || string(bData) != "badplayer\n" {
		t.Fatalf("banlist lost on update: %q %v", bData, err)
	}
}

func TestInstallHistoricalVersionFromWikiCatalog(t *testing.T) {
	oldZip := archiveFixture(t, terrariaServerArchiveEntries("1449"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/get/dedicated-servers-names":
			_ = json.NewEncoder(w).Encode([]string{"terraria-server-1462.zip", "terraria-server-1462.zip"})
		case "/wiki":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"parse": map[string]any{
					"externallinks": []string{
						"https://terraria.org/api/download/pc-dedicated-server/terraria-server-1462.zip",
						"https://terraria.org/api/download/pc-dedicated-server/terraria-server-1449.zip",
					},
				},
			})
		case "/pc/terraria-server-1449.zip":
			_, _ = w.Write(oldZip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	a := &Adapter{
		Client:         server.Client(),
		CatalogURL:     server.URL + "/api/get/dedicated-servers-names",
		WikiCatalogURL: server.URL + "/wiki",
		PCDownloadBase: server.URL + "/pc/",
		OS:             osLinux,
		Arch:           archAMD64,
		AllowTestHTTP:  true,
	}
	dir := filepath.Join(t.TempDir(), "srv")
	res, err := call(t, a, "provision.install", sdk.ServerContext{
		TypeID:    TypePC,
		Directory: dir,
		Version:   "1.4.4.9",
	})
	if err != nil {
		t.Fatalf("historical install failed: %v", err)
	}
	if res.(sdk.ProvisionResult).Version != "1.4.4.9" {
		t.Fatalf("unexpected installed version: %#v", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "TerrariaServer.bin.x86_64")); err != nil {
		t.Fatalf("expected binary: %v", err)
	}
}

func TestInstallWithCrimsonWorldEvilPregeneratesWorld(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture runs on POSIX")
	}
	entries := terrariaServerArchiveEntries("1462")
	answersPath := filepath.Join(t.TempDir(), "answers.txt")
	entries["1462/Linux/TerrariaServer.bin.x86_64"] = `#!/bin/sh
set -eu
cfg=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-config" ]; then
    cfg="$2"
    shift 2
    continue
  fi
  shift
done
worldpath=$(sed -n 's/^worldpath=//p' "$cfg")
printf 'Choose World: '
IFS= read -r a1
printf 'Choose size: '
IFS= read -r a2
printf 'Choose difficulty: '
IFS= read -r a3
printf 'Choose world evil: '
IFS= read -r a4
printf 'Enter world name: '
IFS= read -r a5
printf 'Enter Seed (Leave Blank For Random):'
IFS= read -r a6
printf 'Enter Seed Number to enable/disable it (Leave Blank To Continue): '
IFS= read -r a7
printf '%s\n%s\n%s\n%s\n%s\n%s\n%s\n' "$a1" "$a2" "$a3" "$a4" "$a5" "$a6" "$a7" > ` + answersPath + `
printf '50.0%% - Generating\n100.0%% - Finalizing world\n'
printf 'world-data' > "$worldpath/$a5.wld"
printf 'Choose World: '
exec sleep 5
`
	archive := archiveFixture(t, entries)
	a, _ := fixture(t, archive, archive, "terraria-server-1462.zip", "terraria-server-1462.zip")
	a.OS = osLinux

	dir := filepath.Join(t.TempDir(), "srv")
	res, err := call(t, a, "provision.install", sdk.ServerContext{
		TypeID:    TypePC,
		Directory: dir,
		Version:   "1.4.6.2",
		Configuration: map[string]any{
			"worldname":  "EvilWorld",
			"autocreate": 3,
			"difficulty": 1,
			"worldevil":  "crimson",
			"seed":       "MySeed",
		},
	})
	if err != nil {
		t.Fatalf("install with crimson worldevil failed: %v", err)
	}
	prov := res.(sdk.ProvisionResult)
	if prov.Configuration["worldevil"] != "crimson" {
		t.Fatalf("expected worldevil=crimson, got %#v", prov.Configuration["worldevil"])
	}
	worldBytes, err := os.ReadFile(filepath.Join(dir, worldsDirName, "EvilWorld.wld"))
	if err != nil || string(worldBytes) != "world-data" {
		t.Fatalf("expected pregenerated EvilWorld.wld, got %q %v", worldBytes, err)
	}
	ansBytes, err := os.ReadFile(answersPath)
	if err != nil {
		t.Fatal(err)
	}
	wantAnswers := "n\n3\n2\n3\nEvilWorld\nMySeed\n\n"
	if string(ansBytes) != wantAnswers {
		t.Fatalf("unexpected wizard answers: got %q, want %q", string(ansBytes), wantAnswers)
	}
	cfgBytes, err := os.ReadFile(filepath.Join(dir, serverConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfgBytes), "worldevil=") {
		t.Fatalf("serverconfig.txt must not contain worldevil=:\n%s", cfgBytes)
	}
}

func TestImportAndRestorePreserveNetworkConfig(t *testing.T) {
	a := &Adapter{OS: osLinux, Arch: archAMD64}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "TerrariaServer.bin.x86_64"), []byte("bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, serverConfigFile), []byte("port=7890\nmaxplayers=16\nworld=/old/path/ImportedWorld.wld\nsecure=1\nupnp=0\nslowliquids=1\n"), 0600); err != nil {
		t.Fatal(err)
	}

	res, err := call(t, a, "provision.import", sdk.ServerContext{
		TypeID:    TypePC,
		Directory: dir,
		Version:   "1.4.6.2",
	})
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}
	imported := res.(sdk.ProvisionResult).Configuration
	if imported["port"] != 7890 || imported["maxplayers"] != 16 || imported["worldname"] != "ImportedWorld" || imported["secure"] != true || imported["upnp"] != false || imported["slowliquids"] != true {
		t.Fatalf("unexpected imported config: %#v", imported)
	}

	restoreCtx := sdk.RestoreContext{
		ServerContext: sdk.ServerContext{
			TypeID:        TypePC,
			Directory:     dir,
			Status:        "STOPPED",
			Version:       "1.4.6.2",
			Port:          7777,
			Configuration: map[string]any{"port": 7890, "worldname": "ImportedWorld"},
		},
		TargetConfiguration: map[string]any{"port": 7799, "ip": "127.0.0.1"},
	}
	rawRestore, _ := json.Marshal(restoreCtx)
	restoreRes, err := a.Handle(context.Background(), "restore.prepare", rawRestore)
	if err != nil {
		t.Fatalf("restore.prepare failed: %v", err)
	}
	restoredCfg := restoreRes.(sdk.ProvisionResult).Configuration
	if restoredCfg["port"] != 7799 || restoredCfg["ip"] != "127.0.0.1" {
		t.Fatalf("target network not preserved: %#v", restoredCfg)
	}
	cfgText, _ := os.ReadFile(filepath.Join(dir, serverConfigFile))
	if !strings.Contains(string(cfgText), "port=7799") || !strings.Contains(string(cfgText), "ip=127.0.0.1") {
		t.Fatalf("serverconfig.txt missing restored network:\n%s", cfgText)
	}
}

func TestRejectsZipSlipAndSymlinks(t *testing.T) {
	badZip := archiveFixture(t, map[string]string{
		"1462/Linux/../../evil": "bad",
	})
	a, _ := fixture(t, badZip, badZip, "terraria-server-1462.zip", "terraria-server-1462.zip")
	_, err := call(t, a, "provision.install", sdk.ServerContext{
		TypeID:    TypePC,
		Directory: filepath.Join(t.TempDir(), "srv"),
		Version:   "1.4.6.2",
	})
	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("expected unsafe zip rejection, got %v", err)
	}

	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: "1462/Linux/TerrariaServer.bin.x86_64", Method: zip.Deflate}
	hdr.SetMode(os.ModeSymlink | 0777)
	w, _ := z.CreateHeader(hdr)
	_, _ = w.Write([]byte("/etc/passwd"))
	_ = z.Close()

	a2, _ := fixture(t, buf.Bytes(), buf.Bytes(), "terraria-server-1462.zip", "terraria-server-1462.zip")
	_, err = call(t, a2, "provision.install", sdk.ServerContext{
		TypeID:    TypePC,
		Directory: filepath.Join(t.TempDir(), "srv2"),
		Version:   "1.4.6.2",
	})
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}
}

func TestBackupHooksAndTunnelDescribe(t *testing.T) {
	a := &Adapter{OS: osLinux, Arch: archAMD64}

	policyRes, err := call(t, a, "backup.policy", sdk.ServerContext{TypeID: TypePC})
	if err != nil {
		t.Fatal(err)
	}
	policy := policyRes.(sdk.BackupPolicy)
	if len(policy.Includes) != 3 {
		t.Fatalf("unexpected backup includes: %#v", policy.Includes)
	}

	prepRes, err := call(t, a, sdk.MethodPrepareOnlineBackup, sdk.ServerContext{TypeID: TypePC})
	if err != nil {
		t.Fatal(err)
	}
	prep := prepRes.(sdk.OnlineBackupHookResult)
	if !prep.Handled || len(prep.Commands) != 1 || prep.Commands[0] != "save" {
		t.Fatalf("unexpected online backup prep: %#v", prep)
	}

	descRes, err := call(t, a, sdk.MethodTunnelDescribe, sdk.ServerContext{
		TypeID:        TypeMobile,
		Port:          7777,
		Configuration: map[string]any{"ip": "127.0.0.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	desc := descRes.(sdk.TunnelDescriptor)
	if !desc.Supported || desc.Protocol != "tcp" || desc.LocalPort != 7777 || desc.LocalIP != "127.0.0.1" || desc.ProviderHints["playit.tunnelType"] != "terraria" {
		t.Fatalf("unexpected tunnel descriptor: %#v", desc)
	}
}

func TestValidationRejectsInvalidSettings(t *testing.T) {
	a := &Adapter{OS: osLinux, Arch: archAMD64}
	for _, tc := range []struct {
		name string
		cfg  map[string]any
	}{
		{name: "traversal worldname", cfg: map[string]any{"worldname": "../evil"}},
		{name: "newline motd", cfg: map[string]any{"motd": "hello\nworld"}},
		{name: "bad ip", cfg: map[string]any{"ip": "not-an-ip"}},
		{name: "bad difficulty", cfg: map[string]any{"difficulty": 9}},
		{name: "bad worldevil", cfg: map[string]any{"worldevil": "hallow"}},
		{name: "unknown key", cfg: map[string]any{"unknown": "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := call(t, a, "configuration.validate", sdk.ServerContext{
				TypeID:        TypePC,
				Configuration: tc.cfg,
			})
			if err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		rawIP  string
		wantIP string
	}{
		{name: "whitespace only clears ip", rawIP: "   ", wantIP: ""},
		{name: "padded ipv4 trims cleanly", rawIP: " 127.0.0.1 ", wantIP: "127.0.0.1"},
		{name: "ipv6 literal accepted", rawIP: "::1", wantIP: "::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := call(t, a, "configuration.validate", sdk.ServerContext{
				TypeID:        TypePC,
				Configuration: map[string]any{"ip": tc.rawIP},
			})
			if err != nil {
				t.Fatalf("expected %s to validate, got %v", tc.name, err)
			}
			got := res.(map[string]any)["ip"]
			if got != tc.wantIP {
				t.Fatalf("expected normalized ip %q, got %#v", tc.wantIP, got)
			}
		})
	}
}

func TestJSONRPCHandshakeAndReconcile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pipe test runs on POSIX")
	}
	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := &Adapter{OS: osLinux, Arch: archAMD64}
	done := make(chan error, 1)
	go func() {
		done <- sdk.Serve(ctx, serverRead, serverWrite, a.Handle)
	}()

	client := sdk.NewClient(clientRead, clientWrite)
	defer client.Close()

	var manifest sdk.Manifest
	if err := client.Call(ctx, "handshake", map[string]int{"protocolMajor": 1}, &manifest); err != nil {
		t.Fatalf("handshake failed: %v", err)
	}
	if manifest.ID != ID || len(manifest.Types) != 2 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	if err := client.Call(ctx, "reconcile", []sdk.ServerContext{}, nil); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	_ = clientWrite.Close()
	if err := <-done; err != nil {
		t.Fatalf("serve failed: %v", err)
	}
}

func TestLocalizedCommandsReadyPatternAndIPFlag(t *testing.T) {
	a := &Adapter{OS: osLinux, Arch: archAMD64}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "TerrariaServer.bin.x86_64"), []byte("bin"), 0700); err != nil {
		t.Fatal(err)
	}

	readyRe := regexp.MustCompile(terrariaReadyPattern)
	for _, sample := range []string{
		"Listening on port 7777",
		"Zuhören auf Port 7777",
		"Escuchando en puerto 7777",
		"Écoute sur port 7777",
		"Ascolto su porta 7777",
		"Nasłuchiwanie na porcie 7777",
		"Aguardando na porta 7777",
		"Прослушивание порта 7777",
		"正在侦听端口7777",
		"正在偵聽連接埠7777",
		"ポート7777が待ち受け状態",
		"7777번 포트 수신 대기 중",
	} {
		if !readyRe.MatchString(sample) {
			t.Fatalf("terrariaReadyPattern did not match %q", sample)
		}
	}

	for _, tc := range []struct {
		lang     string
		wantExit string
		wantSave string
	}{
		{lang: "en-US", wantExit: "exit", wantSave: "save"},
		{lang: "es-ES", wantExit: "exit", wantSave: "save"},
		{lang: "de-DE", wantExit: "verlassen", wantSave: "speichern"},
		{lang: "fr-FR", wantExit: "quitter", wantSave: "sauvegarder"},
		{lang: "it-IT", wantExit: "esci", wantSave: "salva"},
		{lang: "ru-RU", wantExit: "выйти", wantSave: "сохранить"},
		{lang: "ko-KR", wantExit: "종료", wantSave: "저장"},
		{lang: "zh-Hant", wantExit: "退出", wantSave: "儲存"},
	} {
		planRes, err := call(t, a, "execution.plan", sdk.ServerContext{
			TypeID:        TypePC,
			Directory:     dir,
			Port:          7777,
			Configuration: map[string]any{"language": tc.lang, "ip": "127.0.0.1"},
		})
		if err != nil {
			t.Fatalf("execution.plan (%s) failed: %v", tc.lang, err)
		}
		plan := planRes.(sdk.ExecutionPlan)
		if plan.Stop.Command != tc.wantExit {
			t.Fatalf("%s: expected stop %q, got %q", tc.lang, tc.wantExit, plan.Stop.Command)
		}
		if !slices.Contains(plan.Args, "-ip") || !slices.Contains(plan.Args, "127.0.0.1") {
			t.Fatalf("%s: expected -ip 127.0.0.1 in args, got %#v", tc.lang, plan.Args)
		}

		prepRes, err := call(t, a, sdk.MethodPrepareOnlineBackup, sdk.ServerContext{
			TypeID:        TypePC,
			Directory:     dir,
			Configuration: map[string]any{"language": tc.lang},
		})
		if err != nil {
			t.Fatalf("backup.prepare_online (%s) failed: %v", tc.lang, err)
		}
		prep := prepRes.(sdk.OnlineBackupHookResult)
		if len(prep.Commands) != 1 || prep.Commands[0] != tc.wantSave {
			t.Fatalf("%s: expected save %q, got %#v", tc.lang, tc.wantSave, prep.Commands)
		}
	}
}
