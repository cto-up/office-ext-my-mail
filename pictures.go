package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	_ "image/gif" // what an email shows
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	// maxPictureBytes is one as it comes, maxPixels one unfolded in memory (24
	// MB), and pictureWidth what is given of it.
	maxPictureBytes = 2 << 20
	maxPixels       = 6 << 20
	pictureWidth    = 1000
	// maxPicture is one as it is given: one always fits in an answer.
	maxPicture  = 150 << 10
	pictureTime = 5 * time.Second
	// picturesTime is for all those of one answer.
	picturesTime = 12 * time.Second
)

// remote gets a picture for a person who asked to see it. Its server sees ours,
// without a cookie, and nothing of the person but the address it chose.
func (x *service) remote(ctx context.Context, address string) []byte {
	ctx, cancel := context.WithTimeout(ctx, pictureTime)
	defer cancel()
	if u, err := url.Parse(address); err != nil || u.Scheme != "https" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "image/png, image/jpeg, image/gif")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	res, err := x.web.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || res.ContentLength > maxPictureBytes {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxPictureBytes+1))
	if err != nil || len(raw) > maxPictureBytes {
		return nil
	}
	return raw
}

// redrawn is a picture drawn again, so that nothing but its points reaches the
// page: "" for what is no picture, or too large a one.
func redrawn(raw []byte) string {
	size, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || size.Width < 1 || size.Height < 1 || size.Width > maxPixels/size.Height {
		return ""
	}
	from, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	for width := min(size.Width, pictureWidth); width >= 100 || width == size.Width; width /= 2 {
		small, opaque := smaller(from, width)
		var b bytes.Buffer
		kind := "image/png"
		if opaque {
			kind, err = "image/jpeg", jpeg.Encode(&b, small, &jpeg.Options{Quality: 80})
		} else {
			err = png.Encode(&b, small)
		}
		if err == nil && b.Len() <= maxPicture {
			return "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(b.Bytes())
		}
	}
	return ""
}

// smaller averages the points each new one stands for.
func smaller(from image.Image, width int) (*image.NRGBA, bool) {
	at := from.Bounds()
	height := max(at.Dy()*width/at.Dx(), 1)
	to := image.NewNRGBA(image.Rect(0, 0, width, height))
	opaque := true
	for y := range height {
		y0, y1 := at.Min.Y+y*at.Dy()/height, at.Min.Y+max((y+1)*at.Dy()/height, y*at.Dy()/height+1)
		for x := range width {
			x0, x1 := at.Min.X+x*at.Dx()/width, at.Min.X+max((x+1)*at.Dx()/width, x*at.Dx()/width+1)
			var r, g, b, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb, ca := from.At(sx, sy).RGBA()
					r, g, b, a, n = r+uint64(cr), g+uint64(cg), b+uint64(cb), a+uint64(ca), n+1
				}
			}
			c := color.RGBA64{R: uint16(r / n), G: uint16(g / n), B: uint16(b / n), A: uint16(a / n)}
			opaque = opaque && c.A == 0xffff
			to.Set(x, y, c)
		}
	}
	return to, opaque
}
