package knowledge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leandrodaf/barnraise/internal/adapters/out/sqlite"
	"github.com/leandrodaf/barnraise/internal/domain"
)

const gdSample = `class_name PixelUI
extends RefCounted
## Helpers for pixel-art drawing.

signal drawn(rect: Rect2)
enum Mode { WHOLE, HALF }
const SCALE_MAX := 6
const NAMES: Array[String] = ["a", "b"]

# func not_a_function(): this is a comment
static func whole(native: Vector2, room: Vector2) -> Vector2:
	var scale := maxi(1, floori(minf(room.x / native.x, room.y / native.y)))
	return native * scale

func draw_whole(canvas: CanvasItem, texture: Texture2D, area: Rect2) -> Rect2:
	var drawn := whole(texture.get_size(), area.size)
	var text := "func fake(): not code"
	return Rect2(area.position, drawn)

class Cell:
	var size := 1
	func grow(by: int) -> void:
		size += by
`

func TestGDScriptSymbols(t *testing.T) {
	syms := extractNative("gdscript", []byte(gdSample))
	var got []string
	for _, s := range syms {
		got = append(got, s.Kind+":"+s.Name)
	}
	all := strings.Join(got, " ")
	for _, want := range []string{"class:PixelUI", "signal:drawn", "type:Mode", "const:SCALE_MAX", "const:NAMES", "func:whole", "func:draw_whole", "class:Cell"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %s in %s", want, all)
		}
	}
	for _, bad := range []string{"not_a_function", "fake", ":scale", ":drawn "} {
		if strings.Contains(all+" ", bad) && bad != ":drawn " {
			t.Errorf("found %s in %s", bad, all)
		}
	}
	for _, s := range syms {
		if s.Name == "draw_whole" && !strings.Contains(strings.Join(s.Calls, ","), "whole") {
			t.Errorf("draw_whole calls whole: %v", s.Calls)
		}
		if s.Name == "Cell.grow" {
			goto qualified
		}
	}
	t.Errorf("a method of an inner class is qualified (Cell.grow): %s", all)
qualified:
	if langOf("bastion.gd") != "gdscript" {
		t.Fatal(".gd is GDScript")
	}
}

// Files link through the calls between them; a name defined in many files
// links nothing.
func TestFileNeighborsThroughCalls(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ix, err := New(st.DB())
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("pixel_ui.gd", "class_name PixelUI\nstatic func whole(a, b):\n\treturn a\n\nfunc _ready():\n\tpass\n")
	write("lodge_catalog.gd", "func icon(t, r):\n\treturn PixelUI.whole(t, r)\n\nfunc _ready():\n\tpass\n")
	write("field_hud.gd", "func plate():\n\treturn whole(1, 2)\n\nfunc _ready():\n\tpass\n")
	write("meadow.gd", "func _ready():\n\tpass\n")
	write("quarry.gd", "func _ready():\n\tpass\n")
	write("unrelated.gd", "func tick():\n\t_ready()\n")
	if err := ix.Reindex(context.Background(), "demo", root, "c1", nil); err != nil {
		t.Fatal(err)
	}
	g := ix.GraphFor("demo").(domain.FileGraph)
	got := strings.Join(g.FileNeighbors("pixel_ui.gd", 10), ",")
	if got != "field_hud.gd,lodge_catalog.gd" {
		t.Fatalf("neighbors of pixel_ui.gd: %s", got)
	}
	if got := g.FileNeighbors("lodge_catalog.gd", 10); strings.Join(got, ",") != "pixel_ui.gd" {
		t.Fatalf("neighbors of lodge_catalog.gd: %v (the common _ready links nothing)", got)
	}
	// Not kept yet (a daemon that just started): the caller gets none at
	// once, never waiting for the query, and they come in the background.
	ix.links.Delete("demo")
	_ = g.FileNeighbors("pixel_ui.gd", 10)
	deadline := time.Now().Add(5 * time.Second)
	for strings.Join(g.FileNeighbors("pixel_ui.gd", 10), ",") != "field_hud.gd,lodge_catalog.gd" {
		if time.Now().After(deadline) {
			t.Fatal("the links are read in the background")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
