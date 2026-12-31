package iconassets

import (
	"embed"
	"path/filepath"

	sdk "github.com/andre-carbajal/naviserver-plugin-sdk"
)

const Terraria = "terraria.png"

//go:embed terraria.png
var files embed.FS

func WriteTerraria(directory string) error {
	return sdk.WriteEmbeddedFS(files, filepath.Join(directory, "assets"))
}
