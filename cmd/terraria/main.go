package main

import (
	sdk "github.com/andre-carbajal/naviserver-plugin-sdk"
	"github.com/andre-carbajal/plugin-terraria/internal/iconassets"
	adapter "github.com/andre-carbajal/plugin-terraria/internal/terraria"
)

func main() {
	terrariaAdapter := adapter.New()
	sdk.RunCLI(sdk.CLIOptions{
		Manifest:    adapter.Manifest,
		Handle:      terrariaAdapter.Handle,
		WriteAssets: iconassets.WriteTerraria,
		UIFiles: map[string][]byte{
			"create-pc.html":     adapter.CreationHTMLPC,
			"create-mobile.html": adapter.CreationHTMLMobile,
		},
	})
}
