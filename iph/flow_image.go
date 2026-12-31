package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png"
	"math"
)

// flowImage is a decoded RGBA image used for local pixel verification, cropping,
// downsampling, and MJPEG live-watch change detection without external dependencies.
type flowImage struct {
	Width  int
	Height int
	RGBA   []byte
}

// normPt is a 0..1000 normalized screen coordinate.
type normPt struct {
	X float64
	Y float64
}

// normRegion is a 0..1000 normalized bounding box (used by close-up zoom crops).
type normRegion struct {
	X float64
	Y float64
	W float64
	H float64
}

// flowShot is one visual observation: a small RGBA thumb for local diffs +
// base64 JPEG payload ready to send to any vision model.
type flowShot struct {
	Thumb     flowImage
	Base64    string
	MediaType string
	ScreenW   int
	ScreenH   int
	Region    *normRegion
}

func decodeFlowImage(raw []byte) (flowImage, error) {
	if len(raw) == 0 {
		return flowImage{}, fmt.Errorf("empty image bytes")
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return flowImage{}, fmt.Errorf("decode image: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return flowImage{}, fmt.Errorf("invalid image dimensions %dx%d", w, h)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Src)
	return flowImage{Width: w, Height: h, RGBA: dst.Pix}, nil
}

// decodeFlowThumb decodes raw JPEG/PNG bytes directly into a small thumbnail
// (long edge <= maxEdge). For JPEG (*image.YCbCr), it samples the Y plane with
// stride directly without converting full-resolution chroma, saving ~20x CPU on
// the 120ms live MJPEG watcher.
func decodeFlowThumb(raw []byte, maxEdge int) (flowImage, error) {
	if len(raw) == 0 {
		return flowImage{}, fmt.Errorf("empty image bytes")
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return flowImage{}, fmt.Errorf("decode image: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return flowImage{}, fmt.Errorf("invalid image dimensions %dx%d", w, h)
	}
	if yc, ok := img.(*image.YCbCr); ok {
		long := max(w, h)
		nw, nh := w, h
		if maxEdge > 0 && long > maxEdge {
			scale := float64(maxEdge) / float64(long)
			nw = max(1, int(math.Round(float64(w)*scale)))
			nh = max(1, int(math.Round(float64(h)*scale)))
		}
		out := make([]byte, nw*nh*4)
		for y := 0; y < nh; y++ {
			sy := b.Min.Y + y*h/nh
			row := y * nw * 4
			for x := 0; x < nw; x++ {
				sx := b.Min.X + x*w/nw
				v := yc.Y[yc.YOffset(sx, sy)]
				off := row + x*4
				out[off], out[off+1], out[off+2], out[off+3] = v, v, v, 255
			}
		}
		return flowImage{Width: nw, Height: nh, RGBA: out}, nil
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Src)
	return resizeFlowImage(flowImage{Width: w, Height: h, RGBA: dst.Pix}, maxEdge), nil
}

func encodeFlowJPEG(img flowImage, quality int) ([]byte, error) {
	if img.Width <= 0 || img.Height <= 0 || len(img.RGBA) < img.Width*img.Height*4 {
		return nil, fmt.Errorf("invalid RGBA image %dx%d", img.Width, img.Height)
	}
	if quality <= 0 || quality > 100 {
		quality = 75
	}
	dst := &image.RGBA{
		Pix:    img.RGBA[:img.Width*img.Height*4],
		Stride: img.Width * 4,
		Rect:   image.Rect(0, 0, img.Width, img.Height),
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

const (
	flowFullMaxEdge   = 768
	flowFullJPEGQual  = 65
	flowZoomMaxEdge   = 1000
	flowZoomJPEGQual  = 80
	flowRawCompactMax = 60 * 1024
)

func makeFlowShot(raw []byte, screenW, screenH int, crop *[4]float64) (flowShot, error) {
	full, err := decodeFlowImage(raw)
	if err != nil {
		return flowShot{}, err
	}
	var region *normRegion
	view := full
	maxEdge, quality := flowFullMaxEdge, flowFullJPEGQual
	if crop != nil {
		c, r := cropFlowRegion(full, *crop)
		view = c
		region = &r
		maxEdge, quality = flowZoomMaxEdge, flowZoomJPEGQual
	}
	encodedView := resizeFlowImage(view, maxEdge)
	var jpg []byte
	isRawJPEG := len(raw) > 2 && raw[0] == 0xff && raw[1] == 0xd8
	if crop == nil && encodedView.Width == full.Width && encodedView.Height == full.Height && isRawJPEG && len(raw) <= flowRawCompactMax {
		jpg = raw
	} else {
		jpg, err = encodeFlowJPEG(encodedView, quality)
		if err != nil {
			return flowShot{}, err
		}
	}
	thumb := resizeFlowImage(full, 240)
	return flowShot{
		Thumb:     thumb,
		Base64:    base64.StdEncoding.EncodeToString(jpg),
		MediaType: "image/jpeg",
		ScreenW:   screenW,
		ScreenH:   screenH,
		Region:    region,
	}, nil
}

func resizeFlowImage(img flowImage, maxEdge int) flowImage {
	if maxEdge <= 0 || (img.Width <= maxEdge && img.Height <= maxEdge) {
		return img
	}
	var nw, nh int
	if img.Width >= img.Height {
		nw = maxEdge
		nh = max(1, int(math.Round(float64(img.Height)*float64(maxEdge)/float64(img.Width))))
	} else {
		nh = maxEdge
		nw = max(1, int(math.Round(float64(img.Width)*float64(maxEdge)/float64(img.Height))))
	}
	out := make([]byte, nw*nh*4)
	sx := float64(img.Width) / float64(nw)
	sy := float64(img.Height) / float64(nh)
	for y := 0; y < nh; y++ {
		y0 := int(float64(y) * sy)
		y1 := max(y0+1, min(img.Height, int(math.Ceil(float64(y+1)*sy))))
		for x := 0; x < nw; x++ {
			x0 := int(float64(x) * sx)
			x1 := max(x0+1, min(img.Width, int(math.Ceil(float64(x+1)*sx))))
			var r, g, b, a, cnt int
			for py := y0; py < y1; py++ {
				row := py * img.Width * 4
				for px := x0; px < x1; px++ {
					off := row + px*4
					r += int(img.RGBA[off])
					g += int(img.RGBA[off+1])
					b += int(img.RGBA[off+2])
					a += int(img.RGBA[off+3])
					cnt++
				}
			}
			dst := (y*nw + x) * 4
			out[dst] = byte(r / cnt)
			out[dst+1] = byte(g / cnt)
			out[dst+2] = byte(b / cnt)
			out[dst+3] = byte(a / cnt)
		}
	}
	return flowImage{Width: nw, Height: nh, RGBA: out}
}

func clampNorm(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1000 {
		return 1000
	}
	return v
}

func cropFlowRegion(img flowImage, box [4]float64) (flowImage, normRegion) {
	x1, y1 := clampNorm(box[0]), clampNorm(box[1])
	x2, y2 := clampNorm(box[2]), clampNorm(box[3])
	if x2 <= x1 {
		x2 = min(1000, x1+100)
	}
	if y2 <= y1 {
		y2 = min(1000, y1+100)
	}
	px1 := max(0, min(img.Width-1, int(math.Floor(x1/1000*float64(img.Width)))))
	py1 := max(0, min(img.Height-1, int(math.Floor(y1/1000*float64(img.Height)))))
	px2 := max(px1+1, min(img.Width, int(math.Ceil(x2/1000*float64(img.Width)))))
	py2 := max(py1+1, min(img.Height, int(math.Ceil(y2/1000*float64(img.Height)))))
	cw, ch := px2-px1, py2-py1
	out := make([]byte, cw*ch*4)
	for y := 0; y < ch; y++ {
		srcOff := ((py1+y)*img.Width + px1) * 4
		dstOff := y * cw * 4
		copy(out[dstOff:dstOff+cw*4], img.RGBA[srcOff:srcOff+cw*4])
	}
	reg := normRegion{
		X: float64(px1) * 1000 / float64(img.Width),
		Y: float64(py1) * 1000 / float64(img.Height),
		W: float64(cw) * 1000 / float64(img.Width),
		H: float64(ch) * 1000 / float64(img.Height),
	}
	return flowImage{Width: cw, Height: ch, RGBA: out}, reg
}

func mapFromCrop(pt normPt, reg normRegion) normPt {
	return normPt{
		X: clampNorm(reg.X + (clampNorm(pt.X)/1000)*reg.W),
		Y: clampNorm(reg.Y + (clampNorm(pt.Y)/1000)*reg.H),
	}
}

func normToScreen(pt normPt, screenW, screenH int) (int, int) {
	x := int(math.Round(clampNorm(pt.X) * float64(screenW) / 1000))
	y := int(math.Round(clampNorm(pt.Y) * float64(screenH) / 1000))
	if x < 0 {
		x = 0
	} else if x >= screenW && screenW > 0 {
		x = screenW - 1
	}
	if y < 0 {
		y = 0
	} else if y >= screenH && screenH > 0 {
		y = screenH - 1
	}
	return x, y
}

func absDiffByte(a, b byte) int {
	if a >= b {
		return int(a - b)
	}
	return int(b - a)
}

// patchChanged checks whether pixels around a normalized point changed between two frames.
func patchChanged(before, after flowImage, pt normPt, radiusPct float64) bool {
	if before.Width != after.Width || before.Height != after.Height || before.Width == 0 {
		return true
	}
	if radiusPct <= 0 {
		radiusPct = 0.08
	}
	cx := int(math.Round(clampNorm(pt.X) / 1000 * float64(before.Width)))
	cy := int(math.Round(clampNorm(pt.Y) / 1000 * float64(before.Height)))
	rx := max(4, int(math.Round(float64(before.Width)*radiusPct)))
	ry := max(4, int(math.Round(float64(before.Height)*radiusPct)))
	x0, x1 := max(0, cx-rx), min(before.Width, cx+rx)
	y0, y1 := max(0, cy-ry), min(before.Height, cy+ry)
	var sumDiff, changedPx, total int
	for y := y0; y < y1; y++ {
		row := y * before.Width * 4
		for x := x0; x < x1; x++ {
			off := row + x*4
			d := (absDiffByte(before.RGBA[off], after.RGBA[off]) +
				absDiffByte(before.RGBA[off+1], after.RGBA[off+1]) +
				absDiffByte(before.RGBA[off+2], after.RGBA[off+2])) / 3
			sumDiff += d
			if d > 18 {
				changedPx++
			}
			total++
		}
	}
	if total == 0 {
		return false
	}
	mean := float64(sumDiff) / float64(total)
	frac := float64(changedPx) / float64(total)
	return mean >= 6.0 || frac >= 0.025
}

// frameChanged reports a meaningful screen-level change (ignoring the top status bar
// where clock/battery ticks happen). Used by the live MJPEG watcher.
func frameChanged(before, after flowImage) bool {
	if before.Width != after.Width || before.Height != after.Height || before.Width == 0 {
		return true
	}
	yStart := before.Height / 12 // skip iOS status bar
	rows := (before.Height - yStart + 1) / 2
	cols := (before.Width + 1) / 2
	total := rows * cols
	if total <= 0 {
		return false
	}
	threshold := max(1, int(math.Ceil(float64(total)*0.04)))
	changedPx := 0
	for y := yStart; y < before.Height; y += 2 {
		row := y * before.Width * 4
		for x := 0; x < before.Width; x += 2 {
			off := row + x*4
			d := (absDiffByte(before.RGBA[off], after.RGBA[off]) +
				absDiffByte(before.RGBA[off+1], after.RGBA[off+1]) +
				absDiffByte(before.RGBA[off+2], after.RGBA[off+2])) / 3
			if d > 22 {
				changedPx++
				if changedPx >= threshold {
					return true
				}
			}
		}
	}
	return false
}

func lumaPlane(img flowImage) []byte {
	n := img.Width * img.Height
	out := make([]byte, n)
	for i := 0; i < n; i++ {
		off := i * 4
		out[i] = byte((int(img.RGBA[off])*77 + int(img.RGBA[off+1])*150 + int(img.RGBA[off+2])*29) >> 8)
	}
	return out
}

// scrollMoved verifies directional content motion on a swipe/scroll.
// `swipeDir` is the finger movement direction:
//   - "up"    -> content moves up    (positive dy shift from after to before)
//   - "down"  -> content moves down  (negative dy shift)
//   - "left"  -> content moves left  (positive dx shift)
//   - "right" -> content moves right (negative dx shift)
func scrollMoved(before, after flowImage, swipeDir string) bool {
	if before.Width != after.Width || before.Height != after.Height || before.Width < 16 || before.Height < 16 {
		return false
	}
	w, h := before.Width, before.Height
	bLuma, aLuma := lumaPlane(before), lumaPlane(after)
	x0, x1 := w/6, w*5/6
	y0, y1 := h/5, h*4/5
	vertical := swipeDir == "up" || swipeDir == "down"
	wantSign := 1
	if swipeDir == "down" || swipeDir == "right" {
		wantSign = -1
	}
	maxShift := max(4, min(h, w)/4)
	step := max(1, maxShift/16)

	scoreAt := func(shift int) float64 {
		var sum, cnt int
		if vertical {
			for y := y0; y < y1; y += 2 {
				by := y + shift
				if by < 0 || by >= h {
					continue
				}
				bRow, aRow := by*w, y*w
				for x := x0; x < x1; x += 2 {
					sum += absDiffByte(bLuma[bRow+x], aLuma[aRow+x])
					cnt++
				}
			}
		} else {
			for y := y0; y < y1; y += 2 {
				row := y * w
				for x := x0; x < x1; x += 2 {
					bx := x + shift
					if bx < 0 || bx >= w {
						continue
					}
					sum += absDiffByte(bLuma[row+bx], aLuma[row+x])
					cnt++
				}
			}
		}
		if cnt == 0 {
			return 1e9
		}
		return float64(sum) / float64(cnt)
	}

	zeroScore := scoreAt(0)
	if zeroScore < 2.0 {
		return false // static screen
	}
	bestShift := 0
	bestScore := zeroScore
	for s := -maxShift; s <= maxShift; s += step {
		if s == 0 {
			continue
		}
		sc := scoreAt(s)
		if sc < bestScore {
			bestScore = sc
			bestShift = s
		}
	}
	if bestShift == 0 {
		return false
	}
	if (bestShift > 0 && wantSign < 0) || (bestShift < 0 && wantSign > 0) {
		return false
	}
	return bestScore <= zeroScore*0.75
}
