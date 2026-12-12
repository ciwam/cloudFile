// Package icons 内嵌 UI 用的矢量图标（SVG，currentColor 跟随文字色），
// 以及 Material Icon Theme 的按文件类型图标（彩色，自带颜色）。
package icons

import (
	"embed"
	_ "embed"
	"path/filepath"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

//go:embed folder.svg
var folderRaw []byte

//go:embed file.svg
var fileRaw []byte

//go:embed cloud.svg
var cloudRaw []byte

//go:embed disk.svg
var diskRaw []byte

//go:embed upload.svg
var uploadRaw []byte

//go:embed download.svg
var downloadRaw []byte

//go:embed refresh.svg
var refreshRaw []byte

//go:embed up.svg
var upRaw []byte

//go:embed gear.svg
var gearRaw []byte

//go:embed clock.svg
var clockRaw []byte

//go:embed trash.svg
var trashRaw []byte

//go:embed check.svg
var checkRaw []byte

//go:embed x.svg
var xRaw []byte

//go:embed dash.svg
var dashRaw []byte

//go:embed info.svg
var infoRaw []byte

//go:embed edit.svg
var editRaw []byte

//go:embed folder-plus.svg
var folderPlusRaw []byte

//go:embed folder-minus.svg
var folderMinusRaw []byte

//go:embed finder.svg
var finderRaw []byte

// 通用图标（currentColor）。
var (
	Folder      = must(folderRaw)
	File        = must(fileRaw)
	Cloud       = must(cloudRaw)
	Disk        = must(diskRaw)
	Upload      = must(uploadRaw)
	Download    = must(downloadRaw)
	Refresh     = must(refreshRaw)
	Up          = must(upRaw)
	Gear        = must(gearRaw)
	Clock       = must(clockRaw)
	Trash       = must(trashRaw)
	Check       = must(checkRaw)
	X           = must(xRaw)
	Dash        = must(dashRaw)
	Info        = must(infoRaw)
	Edit        = must(editRaw)
	FolderPlus  = must(folderPlusRaw)
	FolderMinus = must(folderMinusRaw)
	Finder      = must(finderRaw)
)

// 菜单项图标（template，跟随文字色/高亮色；"make each once"——包级初始化一次）。
var (
	MenuUpload     = mustMenuIcon(uploadRaw)
	MenuTrash      = mustMenuIcon(trashRaw)
	MenuDownload   = mustMenuIcon(downloadRaw)
	MenuRefresh    = mustMenuIcon(refreshRaw)
	MenuInfo       = mustMenuIcon(infoRaw)
	MenuEdit       = mustMenuIcon(editRaw)
	MenuFolder     = mustMenuIcon(folderRaw)
	MenuFolderPlus = mustMenuIcon(folderPlusRaw)
	MenuFinder     = mustMenuIcon(finderRaw)
)

func mustMenuIcon(b []byte) *mygo.MenuIcon {
	ic, err := mygo.NewMenuIconSVG(must(b), true)
	if err != nil {
		panic("icons: " + err.Error())
	}
	return ic
}

//go:embed material
var materialFS embed.FS

// MaterialIcon 返回名字对应的 Material Icon Theme 图标（彩色，自带颜色）。
var (
	materialMu    sync.Mutex
	materialCache = map[string]*ui.SVG{}
)

func materialIcon(name string) *ui.SVG {
	materialMu.Lock()
	defer materialMu.Unlock()
	if s, ok := materialCache[name]; ok {
		return s
	}
	b, err := materialFS.ReadFile("material/" + name + ".svg")
	if err != nil {
		return nil
	}
	s, err := ui.ParseSVG(b)
	if err != nil {
		return nil
	}
	materialCache[name] = s
	return s
}

// FileIcon 返回按文件名（含后缀）匹配的 Material 图标；无匹配时回落到
// 通用 File 图标。
func FileIcon(name string) *ui.SVG {
	lower := strings.ToLower(name)
	if n := materialFiles[lower]; n != "" {
		if s := materialIcon(n); s != nil {
			return s
		}
	}
	ext := strings.TrimPrefix(filepath.Ext(lower), ".")
	if ext != "" {
		if n := materialFiles[ext]; n != "" {
			if s := materialIcon(n); s != nil {
				return s
			}
		}
	}
	return File
}

// FolderIcon 返回按文件夹名匹配的 Material 图标；无匹配时回落到通用
// Folder 图标。
func FolderIcon(name string) *ui.SVG {
	lower := strings.ToLower(name)
	if n := materialFolders[lower]; n != "" {
		if s := materialIcon(n); s != nil {
			return s
		}
	}
	return Folder
}

func must(b []byte) *ui.SVG {
	s, err := ui.ParseSVG(b)
	if err != nil {
		panic("icons: " + err.Error())
	}
	return s
}
