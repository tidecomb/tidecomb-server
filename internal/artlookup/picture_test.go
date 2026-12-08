package artlookup

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"testing"
)

func encode(t *testing.T, w, h int, format string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var b bytes.Buffer
	var err error
	switch format {
	case "jpeg":
		err = jpeg.Encode(&b, img, nil)
	case "png":
		err = png.Encode(&b, img)
	case "gif":
		err = gif.Encode(&b, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestCheck(t *testing.T) {
	if p, err := CheckPicture(encode(t, 600, 600, "jpeg")); err != nil || p.ContentType != "image/jpeg" || p.Width != 600 {
		t.Errorf("jpeg: %+v %v", p, err)
	}
	if p, err := CheckPicture(encode(t, 500, 400, "png")); err != nil || p.ContentType != "image/png" {
		t.Errorf("png: %+v %v", p, err)
	}
	for name, data := range map[string][]byte{
		"gif":       encode(t, 600, 600, "gif"),
		"too small": encode(t, 100, 100, "jpeg"),
		"too large": encode(t, 6001, 1, "png"),
		"not image": []byte("<html>"),
	} {
		if _, err := CheckPicture(data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPictureFetch(t *testing.T) {
	jpg := encode(t, 600, 600, "jpeg")
	c, n, _ := newTestClient(t, map[string]http.Handler{
		"is1-ssl.mzstatic.com": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ok.jpg":
				_, _ = w.Write(jpg)
			case "/tiny.jpg":
				_, _ = w.Write(encode(t, 100, 100, "jpeg"))
			case "/huge":
				_, _ = w.Write(make([]byte, MaxBytes+10))
			default:
				http.NotFound(w, r)
			}
		}),
		"coverartarchive.org": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://ia800.us.archive.org/front.jpg", http.StatusTemporaryRedirect)
		}),
		"ia800.us.archive.org": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(jpg) }),
	})
	ctx := context.Background()
	p, err := c.Picture(ctx, "https://is1-ssl.mzstatic.com/ok.jpg")
	if err != nil || !bytes.Equal(p.Data, jpg) || p.Width != 600 {
		t.Errorf("ok: %v (bytes must be exactly what was served)", err)
	}
	if _, err := c.Picture(ctx, "https://coverartarchive.org/release-group/x/front-500"); err != nil {
		t.Errorf("CAA redirect to archive.org: %v", err)
	}
	for _, path := range []string{"/tiny.jpg", "/huge", "/missing"} {
		if _, err := c.Picture(ctx, "https://is1-ssl.mzstatic.com"+path); err == nil {
			t.Errorf("%s accepted", path)
		}
	}
	before := n.count()
	if _, err := c.Picture(ctx, "http://is1-ssl.mzstatic.com/ok.jpg"); !errors.Is(err, ErrHostNotAllowed) {
		t.Errorf("http picture: %v", err)
	}
	if n.count() != before {
		t.Error("http picture reached the network")
	}
}
