package buildinfo

// Version 和 Revision 在构建时通过 -ldflags 注入，直接 go build 时显示开发版。
var Version = "dev"
var Revision = "unknown"

type Info struct {
	Version  string `json:"version"`
	Revision string `json:"revision"`
}

func Current() Info {
	return Info{Version: Version, Revision: Revision}
}

func (i Info) String() string {
	return i.Version + " (" + i.Revision + ")"
}
