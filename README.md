# NaviServer Terraria Plugin

Official Terraria Dedicated Server plugin for [NaviServer](https://github.com/andre-carbajal/NaviServer), built with [`naviserver-plugin-sdk`](https://github.com/andre-carbajal/naviserver-plugin-sdk).

Supports creating and managing official dedicated servers for both **Terraria PC** (`terraria-pc`) and **Terraria Mobile** (`terraria-mobile`).

## Supported Platforms

- `linux/amd64`
- `windows/amd64`
- `darwin/amd64`

## Development

### Test & Vet

```bash
go test -race -count=1 ./...
go vet ./...
```

### Build

```bash
go build -trimpath \
  -ldflags "-X github.com/andre-carbajal/plugin-terraria/internal/terraria.PluginVersion=1.0.0" \
  -o terraria ./cmd/terraria
```

### CLI Flags

- `--manifest` — prints the plugin JSON manifest to stdout
- `--write-ui <dir>` — exports `create-pc.html` and `create-mobile.html` into `<dir>`
- `--write-assets <dir>` — exports plugin icon assets into `<dir>/assets/`
- *(no flags)* — runs the NaviServer stdio JSON-RPC plugin server

## Releases

Push a semantic version tag (for example `v1.0.0`) to trigger `.github/workflows/release.yml`:

```bash
git tag v1.0.0
git push origin v1.0.0
```

The release workflow runs tests and `go vet`, cross-compiles `linux/amd64`, `windows/amd64`, and `darwin/amd64`, packages `terraria_<version>_<os>_<arch>.zip` and `.zip.sha256` checksum files, and uploads them to the GitHub Release.
