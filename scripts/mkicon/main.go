// Command mkicon composes the app icon: white brand mark over a dark
// squircle, emitted as an .iconset tree (iconutil turns it into .icns) plus
// a multi-size .ico for the Windows tray. Dev-time tool; outputs are
// committed under cmd/mxkeysd/assets.
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"

	"golang.org/x/image/draw"
)

func main() {
	markPath := flag.String("mark", "", "white-on-transparent mark PNG")
	out := flag.String("out", "", "output directory")
	flag.Parse()

	fd, err := os.Open(*markPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mark:", err)
		os.Exit(1)
	}
	defer fd.Close()
	mark, err := png.Decode(fd)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mark:", err)
		os.Exit(1)
	}

	set := filepath.Join(*out, "icon.iconset")
	if err := os.MkdirAll(set, 0o755); err != nil {
		panic(err)
	}
	for s, n := range map[int]string{
		16: "icon_16x16.png", 32: "icon_16x16@2x.png",
		64: "icon_32x32@2x.png", 128: "icon_128x128.png",
		256: "icon_128x128@2x.png", 512: "icon_256x256.png",
		1024: "icon_512x512@2x.png",
	} {
		var buf bytes.Buffer
		if err := png.Encode(&buf, compose(mark, s)); err != nil {
			panic(err)
		}
		if err := os.WriteFile(filepath.Join(set, n), buf.Bytes(), 0o644); err != nil {
			panic(err)
		}
	}

	// Windows tray icon: PNG-in-ICO (accepted since Vista) at 16/32/48/256.
	var pngs [][]byte
	for _, s := range []int{16, 32, 48, 256} {
		var buf bytes.Buffer
		if err := png.Encode(&buf, compose(mark, s)); err != nil {
			panic(err)
		}
		pngs = append(pngs, buf.Bytes())
	}
	if err := os.WriteFile(filepath.Join(*out, "mxkeysd.ico"), ico(pngs), 0o644); err != nil {
		panic(err)
	}
	fmt.Println("wrote", set, "and", filepath.Join(*out, "mxkeysd.ico"))
}

// compose renders the mark centered on a dark squircle of the given size.
func compose(mark image.Image, size int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	bg := color.NRGBA{R: 0x17, G: 0x17, B: 0x19, A: 255}
	r := float64(size) * 0.225
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			if inRound(float64(x)+0.5, float64(y)+0.5, float64(size), r) {
				dst.SetNRGBA(x, y, bg)
			}
		}
	}
	inset := int(float64(size) * 0.14)
	dr := image.Rect(inset, inset, size-inset, size-inset)
	draw.CatmullRom.Scale(dst, dr, mark, mark.Bounds(), draw.Over, nil)
	return dst
}

func inRound(x, y, s, r float64) bool {
	clx := min(max(x, r), s-r)
	cly := min(max(y, r), s-r)
	dx, dy := x-clx, y-cly
	return dx*dx+dy*dy <= r*r
}

func ico(pngs [][]byte) []byte {
	var hdr bytes.Buffer
	binary.Write(&hdr, binary.LittleEndian, struct{ Res, Type, N uint16 }{0, 1, uint16(len(pngs))})
	off := 6 + 16*len(pngs)
	var dir bytes.Buffer
	for i, p := range pngs {
		var e struct {
			W, H, C, R  byte
			Planes, Bit uint16
			Size, Off   uint32
		}
		s := [4]int{16, 32, 48, 256}[i]
		if s < 256 {
			e.W, e.H = byte(s), byte(s) // 0 means 256 in ICO
		}
		e.Planes, e.Bit = 1, 32
		e.Size, e.Off = uint32(len(p)), uint32(off)
		binary.Write(&dir, binary.LittleEndian, e)
		off += len(p)
	}
	out := append(hdr.Bytes(), dir.Bytes()...)
	for _, p := range pngs {
		out = append(out, p...)
	}
	return out
}
