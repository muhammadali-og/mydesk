//go:build ignore

// mkicon builds a multi-size Windows .ico (PNG-compressed entries) from a PNG.
//
//	cd host && go run ../scripts/mkicon.go ../clientweb/icon-512.png winres/icon.ico
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: mkicon <in.png> <out.ico>")
		os.Exit(2)
	}
	f, err := os.Open(os.Args[1])
	check(err)
	src, err := png.Decode(f)
	f.Close()
	check(err)

	sizes := []int{16, 24, 32, 48, 64, 128, 256}
	var images [][]byte
	for _, s := range sizes {
		var buf bytes.Buffer
		check(png.Encode(&buf, resize(src, s)))
		images = append(images, buf.Bytes())
		// go-winres reads PNG lists more reliably than ICO files
		check(os.WriteFile(fmt.Sprintf("%s-%d.png", strings.TrimSuffix(os.Args[2], ".ico"), s), buf.Bytes(), 0o644))
	}

	var out bytes.Buffer
	binary.Write(&out, binary.LittleEndian, [3]uint16{0, 1, uint16(len(sizes))})
	offset := 6 + 16*len(sizes)
	for i, s := range sizes {
		dim := byte(s)
		if s >= 256 {
			dim = 0
		}
		out.Write([]byte{dim, dim, 0, 0})
		binary.Write(&out, binary.LittleEndian, [2]uint16{1, 32})
		binary.Write(&out, binary.LittleEndian, [2]uint32{uint32(len(images[i])), uint32(offset)})
		offset += len(images[i])
	}
	for _, img := range images {
		out.Write(img)
	}
	check(os.WriteFile(os.Args[2], out.Bytes(), 0o644))
	fmt.Println("wrote", os.Args[2], len(sizes), "sizes")
}

// resize does an area-averaged (premultiplied alpha) downscale to s x s.
func resize(src image.Image, s int) *image.NRGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, s, s))
	for y := 0; y < s; y++ {
		y0, y1 := y*h/s, (y+1)*h/s
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < s; x++ {
			x0, x1 := x*w/s, (x+1)*w/s
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bl, a, n uint64
			for yy := y0; yy < y1 && yy < h; yy++ {
				for xx := x0; xx < x1 && xx < w; xx++ {
					pr, pg, pb, pa := src.At(b.Min.X+xx, b.Min.Y+yy).RGBA() // premultiplied 16-bit
					r, g, bl, a, n = r+uint64(pr), g+uint64(pg), bl+uint64(pb), a+uint64(pa), n+1
				}
			}
			if n == 0 || a == 0 {
				continue
			}
			// un-premultiply the average
			dst.SetNRGBA(x, y, color.NRGBA{
				R: uint8(r * 255 / a), G: uint8(g * 255 / a), B: uint8(bl * 255 / a), A: uint8(a / n >> 8),
			})
		}
	}
	return dst
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
