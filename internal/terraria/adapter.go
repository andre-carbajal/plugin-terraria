// Package terraria implements the official Terraria Dedicated Server adapter for PC and Mobile.
package terraria

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	sdk "github.com/andre-carbajal/naviserver-plugin-sdk"
	"github.com/andre-carbajal/plugin-terraria/internal/iconassets"
)

var PluginVersion = "1.0.0"

const (
	ID         = "terraria"
	TypePC     = "terraria-pc"
	TypeMobile = "terraria-mobile"

	DefaultCatalogURL     = "https://terraria.org/api/get/dedicated-servers-names"
	DefaultWikiCatalogURL = "https://terraria.wiki.gg/api.php?action=parse&page=Server&prop=externallinks&format=json"
	pcDownloadBase        = "https://terraria.org/api/download/pc-dedicated-server/"
	mobileDownloadBase    = "https://terraria.org/api/download/mobile-dedicated-server/"

	maxCatalogBytes          int64 = 64 << 10
	maxWikiCatalogBytes      int64 = 512 << 10
	maxArtifactBytes         int64 = 512 << 20
	maxExpandedArtifactBytes int64 = 1 << 30
	catalogCacheTTL                = 10 * time.Minute
	wikiCatalogTimeout             = 10 * time.Second
	mobileProbeWorkers             = 8

	osLinux   = "linux"
	osWindows = "windows"
	osDarwin  = "darwin"
	archAMD64 = "amd64"

	serverConfigFile = "serverconfig.txt"
	banListFile      = "banlist.txt"
	worldsDirName    = "worlds"

	keyPort        = "port"
	keyIP          = "ip"
	keyWorldName   = "worldname"
	keyAutoCreate  = "autocreate"
	keyDifficulty  = "difficulty"
	keyWorldEvil   = "worldevil"
	keySeed        = "seed"
	keyMaxPlayers  = "maxplayers"
	keyPassword    = "password"
	keyMOTD        = "motd"
	keySecure      = "secure"
	keyUPnP        = "upnp"
	keyLanguage    = "language"
	keyNPCStream   = "npcstream"
	keyPriority    = "priority"
	keySlowLiquids = "slowliquids"

	errFmtInvalidSetting  = "invalid %s"
	errInvalidCatalog     = "invalid Terraria version catalog"
	errInvalidArtifactURL = "invalid official Terraria artifact URL"
	errServerMissing      = "Terraria server executable missing"
	errProviderSizeLimit  = "provider response exceeds size limit"
)

var archiveNamePattern = regexp.MustCompile(`^terraria-server-([0-9]{2,8})\.zip$`)

var (
	defaultClientOnce sync.Once
	defaultHTTPClient *http.Client

	manifestOnce   sync.Once
	cachedManifest sdk.Manifest

	defaultAdapterOnce sync.Once
	defaultAdapter     *Adapter
)

// Adapter implements the Terraria PC and Mobile dedicated server plugin.
type Adapter struct {
	Client             *http.Client
	CatalogURL         string
	WikiCatalogURL     string
	PCDownloadBase     string
	MobileDownloadBase string
	OS, Arch           string
	AllowTestHTTP      bool

	cacheMu      sync.Mutex
	catalogCache map[string]cachedCatalog
}

type cachedCatalog struct {
	fetchedAt time.Time
	entries   []catalogEntry
}

func sharedHTTPClient() *http.Client {
	defaultClientOnce.Do(func() {
		transport := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		defaultHTTPClient = &http.Client{Transport: transport}
	})
	return defaultHTTPClient
}

func New() *Adapter {
	return &Adapter{
		Client:             sharedHTTPClient(),
		CatalogURL:         DefaultCatalogURL,
		WikiCatalogURL:     DefaultWikiCatalogURL,
		PCDownloadBase:     pcDownloadBase,
		MobileDownloadBase: mobileDownloadBase,
		OS:                 runtime.GOOS,
		Arch:               runtime.GOARCH,
	}
}

func numPtr(v float64) *float64 { return &v }
func intPtr(v int) *int         { return &v }

func sharedConfigurationSchema() sdk.Schema {
	return sdk.Schema{
		Type: "object",
		Properties: map[string]sdk.Schema{
			keyPort: {Type: "integer", Default: 7777},
			keyIP: {
				Type:        "string",
				Title:       "Bind IP Address",
				Default:     "",
				Description: "Optional IPv4 or IPv6 address to bind the server to (leave blank to listen on all interfaces).",
			},
			keyWorldName: {
				Type:        "string",
				Title:       "World Name",
				Default:     "TerrariaWorld",
				MinLength:   intPtr(1),
				MaxLength:   intPtr(64),
				Description: "World file name (stored under /worlds) and world title when creating a new world.",
			},
			keyAutoCreate: {
				Type:        "integer",
				Title:       "World Size",
				Default:     2,
				Enum:        []any{1, 2, 3},
				EnumLabels:  map[string]string{"1": "Small", "2": "Medium", "3": "Large"},
				Description: "World size used when auto-creating a world on first startup.",
			},
			keyDifficulty: {
				Type:        "integer",
				Title:       "Difficulty",
				Default:     0,
				Enum:        []any{0, 1, 2, 3},
				EnumLabels:  map[string]string{"0": "Classic", "1": "Expert", "2": "Master", "3": "Journey"},
				Description: "World difficulty applied when auto-creating a new world.",
			},
			keyWorldEvil: {
				Type:        "string",
				Title:       "World Evil",
				Default:     "random",
				Enum:        []any{"random", "corrupt", "crimson"},
				EnumLabels:  map[string]string{"random": "Random", "corrupt": "Corrupt", "crimson": "Crimson"},
				Description: "World evil biome used when creating a new world (Corrupt and Crimson pre-generate the world during installation).",
			},
			keySeed: {
				Type:        "string",
				Title:       "World Seed",
				Default:     "",
				MaxLength:   intPtr(128),
				Description: "Optional world generation seed used when auto-creating a new world.",
			},
			keyPassword: {
				Type:        "string",
				Title:       "Server Password",
				Secret:      true,
				MaxLength:   intPtr(128),
				Description: "Optional password required for players to join.",
			},
			keyMOTD: {
				Type:        "string",
				Title:       "MOTD",
				Default:     "Welcome to Terraria!",
				MaxLength:   intPtr(256),
				Description: "Message of the day displayed to players when joining.",
			},
			keySecure: {
				Type:        "boolean",
				Title:       "Cheat Protection",
				Default:     true,
				Description: "Enable built-in server-side cheat protection (secure=1).",
			},
			keyUPnP: {
				Type:        "boolean",
				Title:       "UPnP Port Forwarding",
				Default:     false,
				Description: "Automatically attempt UPnP port forwarding on startup.",
			},
			keyLanguage: {
				Type:    "string",
				Title:   "Language",
				Default: "en-US",
				Enum:    []any{"en-US", "de-DE", "it-IT", "fr-FR", "es-ES", "ru-RU", "zh-Hans", "pt-BR", "pl-PL", "ja-JP", "ko-KR", "zh-Hant"},
				EnumLabels: map[string]string{
					"en-US":   "English",
					"de-DE":   "Deutsch",
					"it-IT":   "Italiano",
					"fr-FR":   "Français",
					"es-ES":   "Español",
					"ru-RU":   "Русский",
					"zh-Hans": "简体中文",
					"pt-BR":   "Português (BR)",
					"pl-PL":   "Polski",
					"ja-JP":   "日本語",
					"ko-KR":   "한국어",
					"zh-Hant": "繁體中文",
				},
				Description: "Server localization language.",
			},
			keyMaxPlayers: {
				Type:        "integer",
				Title:       "Max Players",
				Section:     "performance",
				Default:     8,
				Minimum:     numPtr(1),
				Maximum:     numPtr(255),
				Description: "Maximum number of simultaneous players allowed (1-255).",
			},
			keyNPCStream: {
				Type:        "integer",
				Title:       "NPC Stream",
				Section:     "performance",
				Default:     60,
				Minimum:     numPtr(0),
				Maximum:     numPtr(600),
				Description: "Reduces enemy skipping at the cost of bandwidth (0 disables).",
			},
			keyPriority: {
				Type:        "integer",
				Title:       "Process Priority",
				Section:     "performance",
				Default:     1,
				Enum:        []any{0, 1, 2, 3, 4, 5},
				EnumLabels:  map[string]string{"0": "Realtime", "1": "High", "2": "Above Normal", "3": "Normal", "4": "Below Normal", "5": "Idle"},
				Description: "Default operating system process scheduling priority.",
			},
			keySlowLiquids: {
				Type:        "boolean",
				Title:       "Slow Liquids",
				Section:     "performance",
				Default:     false,
				Description: "Reduce simultaneous liquid movement to lower CPU load.",
			},
		},
	}
}

func sharedServerType(id, name string) sdk.ServerType {
	return sdk.ServerType{
		ID:           id,
		Name:         name,
		Capabilities: sdk.Capabilities{Console: true, Files: true, Backups: true, Tunnels: true},
		PortAllocations: []sdk.PortAllocation{
			{Name: "game", Protocol: "tcp", ConfigKey: keyPort, HostConfigKey: keyIP, Primary: true},
		},
		Configuration: sharedConfigurationSchema(),
	}
}

func Manifest() sdk.Manifest {
	manifestOnce.Do(func() {
		cachedManifest = sdk.Manifest{
			SchemaVersion:   sdk.SchemaVersion,
			ID:              ID,
			Name:            "Terraria",
			Version:         PluginVersion,
			NaviServerRange: ">=0.0.0",
			ProtocolMajor:   sdk.ProtocolMajor,
			EntryPoint:      sdk.EntryPoint(ID),
			Icon:            "assets/" + iconassets.Terraria,
			Operations: []sdk.OperationDescriptor{
				{Method: "create.options", Scope: "create", Permission: "admin"},
			},
			UI: []sdk.UIContribution{
				{ID: "create-terraria-pc", Title: "Terraria PC", Scope: "create", TypeID: TypePC, Path: "create-pc.html", Operations: []string{"create.options"}},
				{ID: "create-terraria-mobile", Title: "Terraria Mobile", Scope: "create", TypeID: TypeMobile, Path: "create-mobile.html", Operations: []string{"create.options"}},
			},
			Platforms: []sdk.Platform{
				{OS: osLinux, Arch: archAMD64},
				{OS: osWindows, Arch: archAMD64},
				{OS: osDarwin, Arch: archAMD64},
			},
			Types: []sdk.ServerType{
				sharedServerType(TypePC, "Terraria PC"),
				sharedServerType(TypeMobile, "Terraria Mobile"),
			},
		}
	})
	return cachedManifest
}

func requirements() []sdk.ConsentRequirement {
	return []sdk.ConsentRequirement{}
}

func (a *Adapter) host() error {
	if a.Arch != archAMD64 {
		return &sdk.RPCError{Code: sdk.RPCCodeUnsupportedHost, Message: "Terraria dedicated server requires an x86_64/amd64 host"}
	}
	switch a.OS {
	case osLinux, osWindows, osDarwin:
		return nil
	default:
		return &sdk.RPCError{Code: sdk.RPCCodeUnsupportedHost, Message: "Terraria dedicated server requires Linux, Windows, or macOS"}
	}
}

func resolveServerType(typeID string) (string, error) {
	switch strings.TrimSpace(typeID) {
	case TypePC, TypeMobile:
		return strings.TrimSpace(typeID), nil
	case "":
		return TypePC, nil
	default:
		return "", fmt.Errorf("unsupported Terraria server type %q", typeID)
	}
}

func configuration(c sdk.ServerContext) (map[string]any, error) {
	props := sharedConfigurationSchema().Properties
	out := make(map[string]any, len(props))
	for k, s := range props {
		if s.Default != nil {
			out[k] = s.Default
		}
	}
	for k, v := range c.Configuration {
		if _, ok := props[k]; !ok {
			return nil, fmt.Errorf("unsupported Terraria setting %s", k)
		}
		out[k] = v
	}
	if c.Port != 0 {
		if _, ok := c.Configuration[keyPort]; !ok {
			out[keyPort] = c.Port
		}
	}
	for k, s := range props {
		val, exists := out[k]
		if !exists {
			continue
		}
		validated, err := validateConfigField(k, s, val)
		if err != nil {
			return nil, err
		}
		out[k] = validated
	}
	if err := validateTerrariaSettings(out); err != nil {
		return nil, err
	}
	return out, nil
}

func validateConfigField(key string, spec sdk.Schema, val any) (any, error) {
	switch spec.Type {
	case "integer":
		return validateIntegerField(key, spec, val)
	case "boolean":
		if _, ok := val.(bool); !ok {
			return nil, fmt.Errorf("%s must be boolean", key)
		}
		return val, nil
	case "string":
		if err := validateStringField(key, spec, val); err != nil {
			return nil, err
		}
		return val, nil
	default:
		return val, nil
	}
}

func validateIntegerField(key string, spec sdk.Schema, val any) (int, error) {
	n, ok := val.(int)
	if !ok {
		f, yes := val.(float64)
		if !yes || f != float64(int(f)) {
			return 0, fmt.Errorf("%s must be integer", key)
		}
		n = int(f)
	}
	if spec.Minimum != nil && float64(n) < *spec.Minimum {
		return 0, fmt.Errorf(errFmtInvalidSetting, key)
	}
	if spec.Maximum != nil && float64(n) > *spec.Maximum {
		return 0, fmt.Errorf(errFmtInvalidSetting, key)
	}
	if key == keyPort && (n < 1 || n > 65535) {
		return 0, fmt.Errorf(errFmtInvalidSetting, key)
	}
	if len(spec.Enum) > 0 {
		matched := false
		for _, allowed := range spec.Enum {
			if aInt, aOK := allowed.(int); aOK && aInt == n {
				matched = true
				break
			}
		}
		if !matched {
			return 0, fmt.Errorf(errFmtInvalidSetting, key)
		}
	}
	return n, nil
}

func validateStringField(key string, spec sdk.Schema, val any) error {
	str, ok := val.(string)
	if !ok || strings.ContainsAny(str, "\r\n\x00") {
		return fmt.Errorf(errFmtInvalidSetting, key)
	}
	if spec.MinLength != nil && len(str) < *spec.MinLength {
		return fmt.Errorf(errFmtInvalidSetting, key)
	}
	if spec.MaxLength != nil && len(str) > *spec.MaxLength {
		return fmt.Errorf(errFmtInvalidSetting, key)
	}
	if len(spec.Enum) > 0 && !slices.Contains(spec.Enum, any(str)) {
		return fmt.Errorf(errFmtInvalidSetting, key)
	}
	return nil
}

func validateTerrariaSettings(out map[string]any) error {
	worldName, _ := out[keyWorldName].(string)
	trimmed := strings.TrimSpace(worldName)
	if trimmed == "" || trimmed == "." || trimmed == ".." || strings.ContainsAny(trimmed, "/\\\x00") {
		return errors.New("worldname must be a valid single world filename")
	}
	out[keyWorldName] = trimmed
	ip, _ := out[keyIP].(string)
	trimmedIP := strings.TrimSpace(ip)
	if trimmedIP != "" && net.ParseIP(trimmedIP) == nil {
		return errors.New("ip must be an IPv4 or IPv6 literal")
	}
	out[keyIP] = trimmedIP
	return nil
}

func executableRelPath(goos string) string {
	switch goos {
	case osWindows:
		return "TerrariaServer.exe"
	case osDarwin:
		return filepath.Join("Terraria Server.app", "Contents", "MacOS", "TerrariaServer")
	default:
		return "TerrariaServer.bin.x86_64"
	}
}

func Handle(ctx context.Context, m string, p json.RawMessage) (any, error) {
	defaultAdapterOnce.Do(func() {
		defaultAdapter = New()
	})
	return defaultAdapter.Handle(ctx, m, p)
}

func (a *Adapter) Handle(ctx context.Context, m string, p json.RawMessage) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == "create.options" {
		return a.handleCreateOptions(ctx, p)
	}
	if res, handled, err := handleStatelessMethod(m, p); handled {
		return res, err
	}
	var c sdk.ServerContext
	if err := json.Unmarshal(p, &c); err != nil {
		return nil, err
	}
	if _, err := resolveServerType(c.TypeID); err != nil {
		return nil, err
	}
	conf, err := configuration(c)
	if err != nil {
		return nil, err
	}
	return a.handleServerMethod(ctx, m, c, conf)
}

func (a *Adapter) handleCreateOptions(ctx context.Context, p json.RawMessage) (any, error) {
	var request struct {
		TypeID string `json:"typeId"`
	}
	if err := json.Unmarshal(p, &request); err != nil {
		return nil, err
	}
	if request.TypeID != TypePC && request.TypeID != TypeMobile {
		return nil, errors.New("invalid creation type")
	}
	entries, err := a.catalogEntries(ctx, request.TypeID)
	if err != nil {
		return nil, err
	}
	versions := make([]string, len(entries))
	for i, entry := range entries {
		versions[i] = entry.Version
	}
	return map[string]any{"versions": versions}, nil
}

func handleStatelessMethod(m string, p json.RawMessage) (any, bool, error) {
	switch m {
	case sdk.MethodTunnelDescribe:
		res, err := handleTunnelDescribe(p)
		return res, true, err
	case sdk.MethodTunnelSync:
		return sdk.TunnelSyncResult{Handled: false}, true, nil
	case "restore.prepare":
		var restore sdk.RestoreContext
		if err := json.Unmarshal(p, &restore); err != nil {
			return nil, true, err
		}
		res, err := prepareRestore(restore)
		return res, true, err
	case "handshake":
		return Manifest(), true, nil
	case "reconcile":
		return map[string]bool{"ack": true}, true, nil
	case "consent.requirements":
		return requirements(), true, nil
	case "metrics":
		return sdk.Metrics{}, true, nil
	default:
		return nil, false, nil
	}
}

func handleTunnelDescribe(p json.RawMessage) (sdk.TunnelDescriptor, error) {
	var c sdk.ServerContext
	if err := json.Unmarshal(p, &c); err != nil {
		return sdk.TunnelDescriptor{}, err
	}
	localPort := c.Port
	if localPort <= 0 {
		localPort = sdk.ConfigInt(c.Configuration, keyPort, 7777)
	}
	return sdk.TunnelDescriptor{
		Supported:     true,
		Protocol:      "tcp",
		LocalIP:       sdk.ConfigString(c.Configuration, keyIP, ""),
		LocalPort:     localPort,
		ProviderHints: map[string]string{"playit.tunnelType": ID},
	}, nil
}

func localizedCommands(language string) (exitCmd, saveCmd string) {
	switch language {
	case "de-DE":
		return "verlassen", "speichern"
	case "fr-FR":
		return "quitter", "sauvegarder"
	case "it-IT":
		return "esci", "salva"
	case "ru-RU":
		return "выйти", "сохранить"
	case "ko-KR":
		return "종료", "저장"
	case "zh-Hant":
		return "退出", "儲存"
	default:
		return "exit", "save"
	}
}

const terrariaReadyPattern = `Server started|Listening on port|Zuhören auf Port|Escuchando en puerto|Écoute sur port|Ascolto su porta|Nasłuchiwanie na porcie|Aguardando na porta|Прослушивание порта|正在侦听端口|正在偵聽連接埠|ポート[0-9]+が待ち受け状態|[0-9]+번 포트 수신 대기 중`

func (a *Adapter) handleServerMethod(ctx context.Context, m string, c sdk.ServerContext, conf map[string]any) (any, error) {
	switch m {
	case "configuration.validate":
		return conf, nil
	case "configuration.apply":
		if err := applyConfig(c.Directory, conf, true); err != nil {
			return nil, err
		}
		return conf, nil
	case "backup.policy":
		return sdk.BackupPolicy{Includes: []string{worldsDirName, serverConfigFile, banListFile}}, nil
	case sdk.MethodPrepareOnlineBackup:
		_, saveCmd := localizedCommands(sdk.ConfigString(conf, keyLanguage, "en-US"))
		return sdk.OnlineBackupHookResult{
			Handled:          true,
			Commands:         []string{saveCmd},
			WaitMilliseconds: 1500,
		}, nil
	case sdk.MethodFinalizeOnlineBackup:
		return sdk.OnlineBackupHookResult{Handled: true}, nil
	case "execution.plan":
		return a.handleExecutionPlan(c, conf)
	case "provision.import":
		return a.handleImport(ctx, c)
	case "provision.install", "provision.update":
		if err := a.host(); err != nil {
			return nil, err
		}
		version, err := a.install(ctx, c, m == "provision.update", conf)
		if err != nil {
			return nil, err
		}
		sdk.ReportServerProgress(ctx, c, 100, "Installation complete")
		return sdk.ProvisionResult{Version: version, Configuration: conf}, nil
	default:
		return nil, fmt.Errorf("unsupported method %q", m)
	}
}

func (a *Adapter) handleExecutionPlan(c sdk.ServerContext, conf map[string]any) (sdk.ExecutionPlan, error) {
	if err := a.host(); err != nil {
		return sdk.ExecutionPlan{}, err
	}
	binPath := filepath.Join(c.Directory, executableRelPath(a.OS))
	info, err := os.Stat(binPath)
	if err != nil || info.IsDir() {
		return sdk.ExecutionPlan{}, errors.New(errServerMissing)
	}
	if err := os.MkdirAll(filepath.Join(c.Directory, worldsDirName), 0755); err != nil {
		return sdk.ExecutionPlan{}, err
	}
	if err := applyConfig(c.Directory, conf, false); err != nil {
		return sdk.ExecutionPlan{}, err
	}
	env := map[string]string{}
	if a.OS == osLinux {
		env["MONO_IOMAP"] = "all"
	}
	ip := strings.TrimSpace(sdk.ConfigString(conf, keyIP, ""))
	port := conf[keyPort].(int)
	args := []string{"-config", filepath.Join(c.Directory, serverConfigFile)}
	if ip != "" {
		args = append(args, "-ip", ip)
	}
	exitCmd, _ := localizedCommands(sdk.ConfigString(conf, keyLanguage, "en-US"))
	return sdk.ExecutionPlan{
		Executable:   binPath,
		Args:         args,
		Directory:    c.Directory,
		Env:          env,
		Endpoints:    []sdk.Endpoint{{Name: "game", Protocol: "tcp", Host: ip, Port: port}},
		Stop:         sdk.StopPlan{Command: exitCmd, TimeoutSeconds: 30},
		ReadyPattern: terrariaReadyPattern,
	}, nil
}

func (a *Adapter) handleImport(ctx context.Context, c sdk.ServerContext) (sdk.ProvisionResult, error) {
	sdk.ReportServerProgress(ctx, c, 10, "Validating existing installation")
	if err := a.host(); err != nil {
		return sdk.ProvisionResult{}, err
	}
	if info, err := os.Stat(filepath.Join(c.Directory, executableRelPath(a.OS))); err != nil || info.IsDir() {
		return sdk.ProvisionResult{}, errors.New(errServerMissing)
	}
	imported, err := readConfig(c.Directory)
	if err != nil {
		return sdk.ProvisionResult{}, err
	}
	sdk.ReportServerProgress(ctx, c, 100, "Import complete")
	return sdk.ProvisionResult{Version: c.Version, Configuration: imported}, nil
}

type catalogEntry struct {
	Filename   string
	RawVersion string
	Version    string
	URL        string
}

func formatTerrariaVersion(rawDigits string) string {
	if len(rawDigits) >= 3 && len(rawDigits) <= 5 {
		parts := make([]string, len(rawDigits))
		for i := range len(rawDigits) {
			parts[i] = rawDigits[i : i+1]
		}
		return strings.Join(parts, ".")
	}
	return rawDigits
}

func compareTerrariaVersionsDesc(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := max(len(pa), len(pb))
	for i := range n {
		var va, vb int
		if i < len(pa) {
			va, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			vb, _ = strconv.Atoi(pb[i])
		}
		if va != vb {
			return cmp.Compare(vb, va)
		}
	}
	return strings.Compare(b, a)
}

func (a *Adapter) downloadBaseForType(resolvedType string) string {
	if resolvedType == TypeMobile {
		if a.MobileDownloadBase != "" {
			return a.MobileDownloadBase
		}
		return mobileDownloadBase
	}
	if a.PCDownloadBase != "" {
		return a.PCDownloadBase
	}
	return pcDownloadBase
}

func (a *Adapter) buildCatalogEntry(resolvedType, filename string) (catalogEntry, bool) {
	filename = strings.TrimSpace(filename)
	match := archiveNamePattern.FindStringSubmatch(filename)
	if match == nil {
		return catalogEntry{}, false
	}
	baseURL, err := url.Parse(a.downloadBaseForType(resolvedType))
	if err != nil {
		return catalogEntry{}, false
	}
	if !strings.HasSuffix(baseURL.Path, "/") {
		baseURL.Path += "/"
	}
	baseURL.Path += filename
	rawVersion := match[1]
	return catalogEntry{
		Filename:   filename,
		RawVersion: rawVersion,
		Version:    formatTerrariaVersion(rawVersion),
		URL:        baseURL.String(),
	}, true
}

func (a *Adapter) latestCatalogEntry(ctx context.Context, typeID string) (catalogEntry, error) {
	resolvedType, err := resolveServerType(typeID)
	if err != nil {
		return catalogEntry{}, err
	}
	catalogURL := a.CatalogURL
	if catalogURL == "" {
		catalogURL = DefaultCatalogURL
	}
	data, err := a.get(ctx, catalogURL, maxCatalogBytes, "terraria.org")
	if err != nil {
		return catalogEntry{}, err
	}
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		return catalogEntry{}, errors.New(errInvalidCatalog)
	}
	idx := 0
	if resolvedType == TypeMobile {
		idx = 1
	}
	if idx >= len(names) {
		return catalogEntry{}, errors.New("Terraria server package unavailable in catalog")
	}
	entry, ok := a.buildCatalogEntry(resolvedType, names[idx])
	if !ok {
		return catalogEntry{}, errors.New(errInvalidCatalog)
	}
	return entry, nil
}

func (a *Adapter) effectiveWikiCatalogURL() string {
	if a.WikiCatalogURL != "" {
		return a.WikiCatalogURL
	}
	if a.AllowTestHTTP || (a.CatalogURL != "" && a.CatalogURL != DefaultCatalogURL) {
		return ""
	}
	return DefaultWikiCatalogURL
}

func (a *Adapter) wikiCandidateFilenames(ctx context.Context) ([]string, error) {
	wikiURL := a.effectiveWikiCatalogURL()
	if wikiURL == "" {
		return nil, nil
	}
	data, err := a.get(ctx, wikiURL, maxWikiCatalogBytes, "terraria.wiki.gg")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Parse struct {
			ExternalLinks []string `json:"externallinks"`
		} `json:"parse"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(payload.Parse.ExternalLinks))
	filenames := make([]string, 0, len(payload.Parse.ExternalLinks))
	for _, rawLink := range payload.Parse.ExternalLinks {
		u, err := url.Parse(strings.TrimSpace(rawLink))
		if err != nil {
			continue
		}
		if path.Dir(u.Path) != "/api/download/pc-dedicated-server" {
			continue
		}
		filename := path.Base(u.Path)
		if !archiveNamePattern.MatchString(filename) {
			continue
		}
		if _, dup := seen[filename]; dup {
			continue
		}
		seen[filename] = struct{}{}
		filenames = append(filenames, filename)
	}
	return filenames, nil
}

func (a *Adapter) filterAvailableMobileEntries(ctx context.Context, candidates []catalogEntry) []catalogEntry {
	if len(candidates) == 0 {
		return nil
	}
	available := make([]bool, len(candidates))
	sem := make(chan struct{}, mobileProbeWorkers)
	var wg sync.WaitGroup
	for i, candidate := range candidates {
		wg.Add(1)
		go func(idx int, targetURL string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			available[idx] = a.headOK(ctx, targetURL, "terraria.org")
		}(i, candidate.URL)
	}
	wg.Wait()
	out := make([]catalogEntry, 0, len(candidates))
	for i, ok := range available {
		if ok {
			out = append(out, candidates[i])
		}
	}
	return out
}

func (a *Adapter) catalogEntries(ctx context.Context, typeID string) ([]catalogEntry, error) {
	resolvedType, err := resolveServerType(typeID)
	if err != nil {
		return nil, err
	}
	a.cacheMu.Lock()
	if cached, ok := a.catalogCache[resolvedType]; ok && time.Since(cached.fetchedAt) < catalogCacheTTL {
		out := slices.Clone(cached.entries)
		a.cacheMu.Unlock()
		return out, nil
	}
	a.cacheMu.Unlock()

	latest, err := a.latestCatalogEntry(ctx, resolvedType)
	if err != nil {
		return nil, err
	}

	byVersion := map[string]catalogEntry{latest.RawVersion: latest}
	wikiCtx, cancel := context.WithTimeout(ctx, wikiCatalogTimeout)
	defer cancel()
	if filenames, wikiErr := a.wikiCandidateFilenames(wikiCtx); wikiErr == nil && len(filenames) > 0 {
		var extra []catalogEntry
		for _, filename := range filenames {
			entry, ok := a.buildCatalogEntry(resolvedType, filename)
			if !ok {
				continue
			}
			if _, exists := byVersion[entry.RawVersion]; exists {
				continue
			}
			extra = append(extra, entry)
		}
		if resolvedType == TypeMobile {
			extra = a.filterAvailableMobileEntries(wikiCtx, extra)
		}
		for _, entry := range extra {
			byVersion[entry.RawVersion] = entry
		}
	}

	entries := make([]catalogEntry, 0, len(byVersion))
	for _, entry := range byVersion {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(x, y catalogEntry) int {
		return compareTerrariaVersionsDesc(x.Version, y.Version)
	})

	if ctx.Err() == nil {
		a.cacheMu.Lock()
		if a.catalogCache == nil {
			a.catalogCache = make(map[string]cachedCatalog)
		}
		a.catalogCache[resolvedType] = cachedCatalog{
			fetchedAt: time.Now(),
			entries:   slices.Clone(entries),
		}
		a.cacheMu.Unlock()
	}
	return entries, nil
}

func (a *Adapter) resolveInstallEntry(ctx context.Context, typeID, requestedVersion string) (catalogEntry, error) {
	reqVersion := strings.TrimSpace(requestedVersion)
	latest, err := a.latestCatalogEntry(ctx, typeID)
	if err != nil {
		return catalogEntry{}, err
	}
	if reqVersion == "" || reqVersion == "latest" || reqVersion == latest.Version || reqVersion == latest.RawVersion {
		return latest, nil
	}
	entries, err := a.catalogEntries(ctx, typeID)
	if err != nil {
		return catalogEntry{}, err
	}
	for _, entry := range entries {
		if reqVersion == entry.Version || reqVersion == entry.RawVersion {
			return entry, nil
		}
	}
	return catalogEntry{}, fmt.Errorf("requested Terraria version %q is unavailable (latest: %s)", requestedVersion, latest.Version)
}

func (a *Adapter) allowedURL(u *url.URL, allowedHosts []string) bool {
	if a.AllowTestHTTP && isLoopbackHTTP(u.String()) {
		return u.User == nil
	}
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, allowed := range allowedHosts {
		if host == allowed || strings.HasSuffix(host, "."+allowed) {
			return true
		}
	}
	return false
}

func isLoopbackHTTP(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")
}

func (a *Adapter) doRequest(ctx context.Context, method, rawURL string, allowedHosts ...string) (*http.Response, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User != nil {
		return nil, errors.New("invalid provider URL")
	}
	if !a.allowedURL(parsed, allowedHosts) {
		return nil, errors.New("unexpected provider URL")
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 NaviServer-Terraria/"+PluginVersion)
	baseClient := a.Client
	if baseClient == nil {
		baseClient = sharedHTTPClient()
	}
	clientCopy := *baseClient
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !a.allowedURL(req.URL, allowedHosts) {
			return errors.New("unexpected provider redirect")
		}
		if len(via) >= 10 {
			return errors.New("too many provider redirects")
		}
		return nil
	}
	res, err := clientCopy.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, fmt.Errorf("provider HTTP %d", res.StatusCode)
	}
	return res, nil
}

func (a *Adapter) headOK(ctx context.Context, rawURL string, allowedHosts ...string) bool {
	res, err := a.doRequest(ctx, http.MethodHead, rawURL, allowedHosts...)
	if err != nil {
		return false
	}
	_ = res.Body.Close()
	return true
}

func (a *Adapter) openStream(ctx context.Context, rawURL string, maxBytes int64, allowedHosts ...string) (*http.Response, error) {
	res, err := a.doRequest(ctx, http.MethodGet, rawURL, allowedHosts...)
	if err != nil {
		return nil, err
	}
	if res.ContentLength > maxBytes {
		_ = res.Body.Close()
		return nil, errors.New(errProviderSizeLimit)
	}
	return res, nil
}

func (a *Adapter) get(ctx context.Context, rawURL string, maxBytes int64, allowedHosts ...string) ([]byte, error) {
	res, err := a.openStream(ctx, rawURL, maxBytes, allowedHosts...)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New(errProviderSizeLimit)
	}
	return data, nil
}

func (a *Adapter) downloadArchive(ctx context.Context, rawURL, parentDir string) (string, error) {
	res, err := a.openStream(ctx, rawURL, maxArtifactBytes, "terraria.org")
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	if err := os.MkdirAll(parentDir, 0700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(parentDir, ".terraria-archive-*.zip")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	written, copyErr := io.Copy(tmp, io.LimitReader(res.Body, maxArtifactBytes+1))
	closeErr := tmp.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if written > maxArtifactBytes {
		return "", errors.New(errProviderSizeLimit)
	}
	cleanup = false
	return tmpPath, nil
}

func (a *Adapter) install(ctx context.Context, c sdk.ServerContext, update bool, conf map[string]any) (string, error) {
	progress := func(percent float64, message string) {
		if update {
			percent = 25 + percent*0.6
		}
		sdk.ReportServerProgress(ctx, c, percent, message)
	}
	progress(5, "Loading Terraria version catalog")
	entry, err := a.resolveInstallEntry(ctx, c.TypeID, c.Version)
	if err != nil {
		return "", err
	}
	if !(a.AllowTestHTTP && isLoopbackHTTP(entry.URL)) {
		if err := validateOfficialArtifactURL(entry.URL, c.TypeID); err != nil {
			return "", err
		}
	}

	progress(15, "Downloading Terraria dedicated server")
	parent := filepath.Dir(c.Directory)
	archivePath, err := a.downloadArchive(ctx, entry.URL, parent)
	if err != nil {
		return "", err
	}
	defer os.Remove(archivePath)

	stage, err := os.MkdirTemp(parent, ".terraria-stage-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)

	if err := extractTerrariaArchive(ctx, archivePath, stage, a.OS, progress); err != nil {
		return "", err
	}
	if err := ensureExecutablePermissions(stage, a.OS); err != nil {
		return "", err
	}
	if err := a.publishInstall(ctx, c, parent, stage, update, conf, progress); err != nil {
		return "", err
	}
	return entry.Version, nil
}

func validateOfficialArtifactURL(raw, typeID string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || path.Clean(u.Path) != u.Path {
		return errors.New(errInvalidArtifactURL)
	}
	if u.Hostname() != "terraria.org" {
		return errors.New("unexpected Terraria artifact provider")
	}
	wantDir := "/api/download/pc-dedicated-server"
	if typeID == TypeMobile {
		wantDir = "/api/download/mobile-dedicated-server"
	}
	if path.Dir(u.Path) != wantDir || !archiveNamePattern.MatchString(path.Base(u.Path)) {
		return errors.New(errInvalidArtifactURL)
	}
	return nil
}

func osSubdirName(goos string) (string, error) {
	switch goos {
	case osLinux:
		return "Linux", nil
	case osWindows:
		return "Windows", nil
	case osDarwin:
		return "Mac", nil
	default:
		return "", errors.New("unsupported Terraria operating system")
	}
}

func extractTerrariaArchive(ctx context.Context, archivePath, stage, goos string, progress func(float64, string)) error {
	subdir, err := osSubdirName(goos)
	if err != nil {
		return err
	}
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()

	var expanded int64
	extractedFiles := 0
	step := max(1, len(zr.File)/20)
	for i, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, ok, err := matchTerrariaArchiveEntry(f.Name, subdir)
		if err != nil {
			return err
		}
		if ok {
			if err := extractZipEntry(f, rel, stage, &expanded); err != nil {
				return err
			}
			extractedFiles++
		}
		if i%step == 0 || i == len(zr.File)-1 {
			progress(40+35*float64(i+1)/float64(len(zr.File)), "Extracting Terraria server files")
		}
	}
	if extractedFiles == 0 {
		return fmt.Errorf("Terraria archive missing %s server directory", subdir)
	}
	return nil
}

func matchTerrariaArchiveEntry(rawName, subdir string) (string, bool, error) {
	if strings.ContainsAny(rawName, "\\:") || strings.HasPrefix(rawName, "/") {
		return "", false, errors.New("unsafe game archive entry")
	}
	trimmed := strings.TrimSuffix(rawName, "/")
	if trimmed == "" || trimmed == "." {
		return "", false, nil
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == ".." || part == "." {
			return "", false, errors.New("unsafe game archive entry")
		}
	}
	cleanSlash := path.Clean(trimmed)
	parts := strings.Split(cleanSlash, "/")
	// Official Re-Logic zips place OS folders under "<build>/<OS>/..." (depth 1) or "<OS>/..." (depth 0).
	if len(parts) >= 1 && parts[0] == subdir {
		if len(parts) == 1 {
			return "", false, nil
		}
		return strings.Join(parts[1:], "/"), true, nil
	}
	if len(parts) >= 2 && parts[1] == subdir {
		if len(parts) == 2 {
			return "", false, nil
		}
		return strings.Join(parts[2:], "/"), true, nil
	}
	return "", false, nil
}

func extractZipEntry(f *zip.File, relSlash, stage string, expanded *int64) error {
	if f.Mode()&os.ModeSymlink != 0 {
		return errors.New("unsafe symlink in Terraria archive")
	}
	remaining := maxExpandedArtifactBytes - *expanded
	if remaining < 0 || f.UncompressedSize64 > uint64(remaining) {
		return errors.New("game archive exceeds expanded size limit")
	}
	target := filepath.Join(stage, filepath.FromSlash(relSlash))
	cleanStage, err := filepath.Abs(stage)
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(cleanStage, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("unsafe game archive entry")
	}
	if f.FileInfo().IsDir() {
		return os.MkdirAll(absTarget, 0755)
	}
	if err := os.MkdirAll(filepath.Dir(absTarget), 0755); err != nil {
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	mode := f.Mode().Perm()
	if mode == 0 {
		mode = 0644
	}
	out, err := os.OpenFile(absTarget, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		_ = rc.Close()
		return err
	}
	written, copyErr := io.Copy(out, io.LimitReader(rc, remaining+1))
	closeInErr := rc.Close()
	closeOutErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeInErr != nil {
		return closeInErr
	}
	if closeOutErr != nil {
		return closeOutErr
	}
	*expanded += written
	if *expanded > maxExpandedArtifactBytes {
		return errors.New("game archive exceeds expanded size limit")
	}
	return nil
}

func ensureExecutablePermissions(stage, goos string) error {
	bin := filepath.Join(stage, executableRelPath(goos))
	info, err := os.Stat(bin)
	if err != nil || info.IsDir() {
		return errors.New("game archive missing executable")
	}
	if goos == osWindows {
		return nil
	}
	if err := os.Chmod(bin, 0700); err != nil {
		return err
	}
	if goos == osLinux {
		wrapper := filepath.Join(stage, "TerrariaServer")
		if _, err := os.Stat(wrapper); err == nil {
			_ = os.Chmod(wrapper, 0700)
		}
	}
	if goos == osDarwin {
		for _, extra := range []string{
			filepath.Join(stage, "Terraria Server.app", "Contents", "MacOS", "TerrariaServer.bin.osx"),
			filepath.Join(stage, "Terraria Server.app", "Contents", "MacOS", "fixDylibs.sh"),
		} {
			if _, err := os.Stat(extra); err == nil {
				_ = os.Chmod(extra, 0700)
			}
		}
	}
	return nil
}

func (a *Adapter) publishInstall(ctx context.Context, c sdk.ServerContext, parent, stage string, update bool, conf map[string]any, progress func(float64, string)) error {
	if !update {
		entries, err := os.ReadDir(c.Directory)
		if err == nil && len(entries) > 0 {
			return errors.New("install directory must be empty; use import for existing data")
		}
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.MkdirAll(filepath.Join(stage, worldsDirName), 0755); err != nil {
			return err
		}
		if err := ensureBanList(stage); err != nil {
			return err
		}
		worldEvil := sdk.ConfigString(conf, keyWorldEvil, "random")
		if worldEvil == "corrupt" || worldEvil == "crimson" {
			if err := a.pregenerateWorldWithEvil(ctx, stage, conf, progress); err != nil {
				return err
			}
		}
		if err := applyConfig(stage, conf, false); err != nil {
			return err
		}
		progress(95, "Publishing installation")
		if err := os.Remove(c.Directory); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(stage, c.Directory); err != nil {
			return err
		}
		// Rewrite serverconfig.txt with final absolute c.Directory paths after rename.
		if err := applyConfig(c.Directory, conf, false); err != nil {
			return err
		}
		progress(100, "Installation complete")
		return nil
	}

	merged, err := os.MkdirTemp(parent, ".terraria-merged-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(merged)
	if err := copyTree(ctx, c.Directory, merged, false); err != nil {
		return err
	}
	if err := copyTree(ctx, stage, merged, true); err != nil {
		return err
	}
	progress(80, "Preparing replacement")
	if err := sdk.SwapDirectory(c.Directory, merged); err != nil {
		return err
	}
	progress(95, "Applying version update")
	progress(100, "Update complete")
	return nil
}

const worldGenTimeout = 5 * time.Minute

var worldGenProgressPattern = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)%\s*-`)

func worldEvilChoice(worldEvil string) string {
	switch worldEvil {
	case "corrupt":
		return "2"
	case "crimson":
		return "3"
	default:
		return "1"
	}
}

func (a *Adapter) pregenerateWorldWithEvil(ctx context.Context, stage string, conf map[string]any, progress func(float64, string)) error {
	progress(78, "Generating Terraria world")

	worldsDir := filepath.Join(stage, worldsDirName)
	worldName := sdk.ConfigString(conf, keyWorldName, "TerrariaWorld")
	autoCreate := sdk.ConfigInt(conf, keyAutoCreate, 2)
	difficulty := sdk.ConfigInt(conf, keyDifficulty, 0)
	worldEvil := sdk.ConfigString(conf, keyWorldEvil, "random")
	seed := strings.TrimSpace(sdk.ConfigString(conf, keySeed, ""))

	genCfgPath := filepath.Join(stage, ".terraria-worldgen.cfg")
	genCfgContent := fmt.Sprintf("worldpath=%s\nlanguage=en-US\n", worldsDir)
	if err := writeAtomic(genCfgPath, []byte(genCfgContent), 0600); err != nil {
		return err
	}
	defer os.Remove(genCfgPath)

	genCtx, cancel := context.WithTimeout(ctx, worldGenTimeout)
	defer cancel()

	binPath := filepath.Join(stage, executableRelPath(a.OS))
	cmd := exec.CommandContext(genCtx, binPath, "-config", genCfgPath)
	cmd.Dir = stage
	env := append([]string(nil), os.Environ()...)
	env = append(env, "HOME="+stage)
	if a.OS == osLinux {
		env = append(env, "MONO_IOMAP=all")
	}
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to launch Terraria world generator: %w", err)
	}

	type wizardState struct {
		sentNewWorld    bool
		sentSize        bool
		sentDifficulty  bool
		sentEvil        bool
		sentName        bool
		sentSeed        bool
		sentSpecialSeed bool
	}
	var state wizardState
	var tail strings.Builder
	var logTail strings.Builder
	var lineBuf strings.Builder
	lastPct := -1.0
	completed := false

	sendReply := func(reply string) error {
		tail.Reset()
		_, writeErr := io.WriteString(stdin, reply+"\n")
		return writeErr
	}

	reader := bufio.NewReader(stdout)
	for {
		b, readErr := reader.ReadByte()
		if readErr != nil {
			if readErr != io.EOF {
				_ = cmd.Wait()
				return fmt.Errorf("failed reading Terraria world generator output: %w", readErr)
			}
			break
		}
		tail.WriteByte(b)
		if tail.Len() > 1024 {
			s := tail.String()
			tail.Reset()
			tail.WriteString(s[len(s)-512:])
		}
		logTail.WriteByte(b)
		if logTail.Len() > 4096 {
			s := logTail.String()
			logTail.Reset()
			logTail.WriteString(s[len(s)-2048:])
		}

		if b == '\n' || b == '\r' {
			if lineBuf.Len() > 0 && state.sentName {
				if m := worldGenProgressPattern.FindStringSubmatch(lineBuf.String()); m != nil {
					if pct, err := strconv.ParseFloat(m[1], 64); err == nil && pct >= 0 && pct <= 100 && pct-lastPct >= 5 {
						lastPct = pct
						progress(78+pct*0.15, fmt.Sprintf("Generating Terraria world (%.0f%%)", pct))
					}
				}
				lineBuf.Reset()
			}
		} else if lineBuf.Len() < 256 {
			lineBuf.WriteByte(b)
		}

		trimmed := strings.TrimRight(strings.ToLower(tail.String()), " \t")
		switch {
		case strings.HasSuffix(trimmed, "choose world:"):
			if !state.sentNewWorld {
				state.sentNewWorld = true
				if err := sendReply("n"); err != nil {
					_ = stdin.Close()
					_ = cmd.Wait()
					return err
				}
			} else if state.sentName {
				completed = true
			}
		case !state.sentSize && strings.HasSuffix(trimmed, "choose size:"):
			state.sentSize = true
			if err := sendReply(strconv.Itoa(autoCreate)); err != nil {
				_ = stdin.Close()
				_ = cmd.Wait()
				return err
			}
		case !state.sentDifficulty && strings.HasSuffix(trimmed, "choose difficulty:"):
			state.sentDifficulty = true
			if err := sendReply(strconv.Itoa(difficulty + 1)); err != nil {
				_ = stdin.Close()
				_ = cmd.Wait()
				return err
			}
		case !state.sentEvil && strings.HasSuffix(trimmed, "choose world evil:"):
			state.sentEvil = true
			if err := sendReply(worldEvilChoice(worldEvil)); err != nil {
				_ = stdin.Close()
				_ = cmd.Wait()
				return err
			}
		case !state.sentName && strings.HasSuffix(trimmed, "enter world name:"):
			state.sentName = true
			if err := sendReply(worldName); err != nil {
				_ = stdin.Close()
				_ = cmd.Wait()
				return err
			}
		case !state.sentSeed && strings.HasSuffix(trimmed, "enter seed (leave blank for random):"):
			state.sentSeed = true
			if err := sendReply(seed); err != nil {
				_ = stdin.Close()
				_ = cmd.Wait()
				return err
			}
		case !state.sentSpecialSeed && strings.HasSuffix(trimmed, "enter seed number to enable/disable it (leave blank to continue):"):
			state.sentSpecialSeed = true
			if err := sendReply(""); err != nil {
				_ = stdin.Close()
				_ = cmd.Wait()
				return err
			}
		}

		if completed {
			_ = stdin.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			break
		}
	}

	waitErr := cmd.Wait()
	worldFile := filepath.Join(worldsDir, worldName+".wld")
	if info, statErr := os.Stat(worldFile); statErr != nil || info.IsDir() || info.Size() == 0 {
		detail := strings.TrimSpace(logTail.String())
		if errText := strings.TrimSpace(stderrBuf.String()); errText != "" {
			detail = strings.TrimSpace(detail + "\n" + errText)
		}
		if len(detail) > 512 {
			detail = detail[len(detail)-512:]
		}
		if genCtx.Err() != nil {
			return fmt.Errorf("Terraria world generation timed out or canceled: %w", genCtx.Err())
		}
		if waitErr != nil && !completed {
			return fmt.Errorf("Terraria world generation failed (%v): %s", waitErr, detail)
		}
		return fmt.Errorf("Terraria world generation did not produce %s.wld: %s", worldName, detail)
	}
	return nil
}

func copyTree(ctx context.Context, src, dst string, runtimeOnly bool) error {
	return sdk.CopyDir(ctx, src, dst, sdk.CopyDirOptions{
		Skip: func(rel string, _ os.DirEntry) bool {
			if !runtimeOnly {
				return false
			}
			first, _, _ := strings.Cut(rel, "/")
			return first == worldsDirName ||
				first == serverConfigFile ||
				first == banListFile ||
				strings.HasSuffix(first, ".wld") ||
				strings.HasSuffix(first, ".wld.bak")
		},
		SymlinkErr:      errors.New("symlink in Terraria installation is not supported"),
		EnsureParentDir: true,
	})
}

func ensureBanList(dir string) error {
	p := filepath.Join(dir, banListFile)
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	return os.WriteFile(p, []byte(""), 0644)
}

func applyConfig(dir string, conf map[string]any, requireExisting bool) error {
	cfgPath := filepath.Join(dir, serverConfigFile)
	if requireExisting {
		if _, err := os.Stat(cfgPath); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, worldsDirName), 0755); err != nil {
		return err
	}
	if err := ensureBanList(dir); err != nil {
		return err
	}

	worldName := sdk.ConfigString(conf, keyWorldName, "TerrariaWorld")
	worldsPath := filepath.Join(dir, worldsDirName)
	worldFile := filepath.Join(worldsPath, worldName+".wld")
	banFile := filepath.Join(dir, banListFile)

	var lines []string
	lines = append(lines, "# Managed by NaviServer")
	lines = append(lines, fmt.Sprintf("port=%d", sdk.ConfigInt(conf, keyPort, 7777)))
	if ip := strings.TrimSpace(sdk.ConfigString(conf, keyIP, "")); ip != "" {
		lines = append(lines, fmt.Sprintf("ip=%s", ip))
	}
	lines = append(lines,
		fmt.Sprintf("maxplayers=%d", sdk.ConfigInt(conf, keyMaxPlayers, 8)),
		fmt.Sprintf("world=%s", worldFile),
		fmt.Sprintf("worldpath=%s", worldsPath),
		fmt.Sprintf("autocreate=%d", sdk.ConfigInt(conf, keyAutoCreate, 2)),
		fmt.Sprintf("worldname=%s", worldName),
		fmt.Sprintf("difficulty=%d", sdk.ConfigInt(conf, keyDifficulty, 0)),
		fmt.Sprintf("motd=%s", sdk.ConfigString(conf, keyMOTD, "Welcome to Terraria!")),
		fmt.Sprintf("secure=%d", boolToInt(sdk.ConfigBool(conf, keySecure, true))),
		fmt.Sprintf("upnp=%d", boolToInt(sdk.ConfigBool(conf, keyUPnP, false))),
		fmt.Sprintf("banlist=%s", banFile),
		fmt.Sprintf("language=%s", sdk.ConfigString(conf, keyLanguage, "en-US")),
		fmt.Sprintf("npcstream=%d", sdk.ConfigInt(conf, keyNPCStream, 60)),
		fmt.Sprintf("priority=%d", sdk.ConfigInt(conf, keyPriority, 1)),
		fmt.Sprintf("slowliquids=%d", boolToInt(sdk.ConfigBool(conf, keySlowLiquids, false))),
	)
	if seed := strings.TrimSpace(sdk.ConfigString(conf, keySeed, "")); seed != "" {
		lines = append(lines, fmt.Sprintf("seed=%s", seed))
	}
	if password, _ := conf[keyPassword].(string); password != "" {
		lines = append(lines, fmt.Sprintf("password=%s", password))
	}

	content := strings.Join(lines, "\n") + "\n"
	return writeAtomic(cfgPath, []byte(content), 0600)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readConfig(dir string) (map[string]any, error) {
	cfgPath := filepath.Join(dir, serverConfigFile)
	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	kv := map[string]string{}
	for line := range strings.SplitSeq(string(rawBytes), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}

	values := map[string]any{}
	schema := sharedConfigurationSchema().Properties
	for key, spec := range schema {
		raw, ok := kv[key]
		if !ok {
			continue
		}
		switch spec.Type {
		case "integer":
			n, err := strconv.Atoi(raw)
			if err != nil {
				return nil, fmt.Errorf("invalid imported %s", key)
			}
			values[key] = n
		case "boolean":
			if raw == "1" {
				values[key] = true
			} else if raw == "0" {
				values[key] = false
			} else {
				b, err := strconv.ParseBool(raw)
				if err != nil {
					return nil, fmt.Errorf("invalid imported %s", key)
				}
				values[key] = b
			}
		default:
			values[key] = raw
		}
	}
	if _, ok := values[keyWorldName]; !ok {
		if rawWorld, hasWorld := kv["world"]; hasWorld && rawWorld != "" {
			base := filepath.Base(strings.ReplaceAll(rawWorld, "\\", "/"))
			base = strings.TrimSuffix(base, ".wld")
			if base != "" {
				values[keyWorldName] = base
			}
		}
	}
	return configuration(sdk.ServerContext{Configuration: values})
}

func prepareRestore(r sdk.RestoreContext) (sdk.ProvisionResult, error) {
	return sdk.PrepareRestore(r, func(r sdk.RestoreContext) (sdk.ProvisionResult, error) {
		archived, err := readConfig(r.Directory)
		if err != nil {
			return sdk.ProvisionResult{}, err
		}
		target := r.TargetConfiguration
		if target == nil {
			target = r.Configuration
		}
		targetCtx := r.ServerContext
		targetCtx.Configuration = target
		network, err := configuration(targetCtx)
		if err != nil {
			return sdk.ProvisionResult{}, err
		}
		archived[keyPort] = network[keyPort]
		archived[keyIP] = network[keyIP]
		if _, err := configuration(sdk.ServerContext{Configuration: archived}); err != nil {
			return sdk.ProvisionResult{}, err
		}
		if err := applyConfig(r.Directory, archived, true); err != nil {
			return sdk.ProvisionResult{}, err
		}
		return sdk.ProvisionResult{Version: r.Version, Configuration: archived}, nil
	})
}
