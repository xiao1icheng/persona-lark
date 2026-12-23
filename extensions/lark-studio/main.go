package main

import (
	_ "embed"
	"encoding/json"

	"github.com/nwverse/persona/sdk/go/ext"
)

//go:embed persona-extension.json
var manifest []byte

func main() { ext.Main(program()) }

func program() ext.Program {
	var m struct{ ID, Name, Version string }
	_ = json.Unmarshal(manifest, &m)
	a := &app{name: m.Name}
	return ext.Program{
		ID:       m.ID,
		Version:  m.Version,
		Manifest: manifest,
		Init:     a.init,
		UI: map[string]ext.Page{
			"vip-radar":         {Render: a.vipRadarView, Action: a.vipRadarAction},
			"task-queue":        {Render: a.taskQueueView, Action: a.taskQueueAction},
			"account-pool":      {Render: a.accountPoolView, Action: a.accountPoolAction},
			"lark-studio":       {Render: a.home, Action: a.homeAction},
			"lark-studio-today": {Render: a.today},
		},
		Namespaces: map[string]ext.Handler{
			ext.MCPToolsNamespace: a.mcpNamespace,
		},
	}
}
