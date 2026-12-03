package deployment

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Every ffmpeg and ffprobe command is built by internal/mediaexec, which opens local inputs under
// -protocol_whitelist file,crypto,data (the packaged build has network protocols
// compiled in), and opens a transcode worker's single loopback relay input under
// -protocol_whitelist http,tcp and -format_whitelist of single-file demuxers. A command built with
// exec.Command or exec.CommandContext directly must run a named non-media tool, pass its arguments
// through mediaexec.FFmpegArgs, FFprobeArgs or RemoteFFmpegArgs, or be one of the generic launchers
// below, which never run FFmpeg.
func TestEveryMediaCommandIsBuiltWithTheProtocolWhitelist(t *testing.T) {
	nonMediaTools := map[string]bool{"docker": true, "uname": true, "go": true, "sync": true, "purge": true, "sh": true}
	genericLaunchers := map[string]bool{
		"internal/extensions/runner.go:worker":           true, // the extension worker binary
		"cmd/velvet-scan-baseline/procshim/main.go:real": true, // the measured process, re-executed
		"cmd/velvet-scan-baseline/host.go:name":          true, // uname and sw_vers for host facts
	}
	root := "../.."
	files := token.NewFileSet()
	checked := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case "node_modules", "testdata", "sdk", "bundled-plugins":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		relative, _ := filepath.Rel(root, path)
		relative = filepath.ToSlash(relative)
		if relative == "internal/mediaexec/mediaexec.go" {
			return nil
		}
		parsed, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (selector.Sel.Name != "Command" && selector.Sel.Name != "CommandContext") {
				return true
			}
			if pkg, ok := selector.X.(*ast.Ident); !ok || pkg.Name != "exec" {
				return true
			}
			checked++
			arguments := call.Args
			if selector.Sel.Name == "CommandContext" && len(arguments) > 0 {
				arguments = arguments[1:]
			}
			if len(arguments) == 0 {
				return true
			}
			if literal, ok := arguments[0].(*ast.BasicLit); ok && literal.Kind == token.STRING {
				if name, _ := strconv.Unquote(literal.Value); nonMediaTools[name] {
					return true
				}
			}
			if ident, ok := arguments[0].(*ast.Ident); ok && genericLaunchers[relative+":"+ident.Name] {
				return true
			}
			whitelisted := false
			for _, argument := range arguments[1:] {
				ast.Inspect(argument, func(inner ast.Node) bool {
					if inner, ok := inner.(*ast.SelectorExpr); ok {
						if pkg, ok := inner.X.(*ast.Ident); ok && pkg.Name == "mediaexec" &&
							(inner.Sel.Name == "FFmpegArgs" || inner.Sel.Name == "FFprobeArgs" ||
								inner.Sel.Name == "RemoteFFmpegArgs") {
							whitelisted = true
						}
					}
					return !whitelisted
				})
			}
			if !whitelisted {
				t.Errorf("%s: exec.%s builds a command without mediaexec's protocol whitelist",
					files.Position(call.Pos()), selector.Sel.Name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 5 {
		t.Fatalf("checked only %d command constructions", checked)
	}
}

// RemoteFFmpeg / RemoteFFmpegArgs widen the protocol whitelist for the worker's
// loopback relay; only internal/remotetranscode may call them.
func TestRemoteFFmpegIsUsedOnlyByTheTranscodeWorker(t *testing.T) {
	root := "../.."
	files := token.NewFileSet()
	calls := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case "node_modules", "testdata", "sdk", "bundled-plugins":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		relative, _ := filepath.Rel(root, path)
		relative = filepath.ToSlash(relative)
		if relative == "internal/mediaexec/mediaexec.go" {
			return nil
		}
		parsed, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok || (selector.Sel.Name != "RemoteFFmpeg" && selector.Sel.Name != "RemoteFFmpegArgs") {
				return true
			}
			pkg, ok := selector.X.(*ast.Ident)
			if !ok || pkg.Name != "mediaexec" {
				return true
			}
			calls++
			if !strings.HasPrefix(relative, "internal/remotetranscode/") {
				t.Errorf("%s: mediaexec.%s may be called only by internal/remotetranscode",
					files.Position(selector.Pos()), selector.Sel.Name)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls == 0 {
		t.Fatal("no call to mediaexec.RemoteFFmpeg found in internal/remotetranscode")
	}
}
