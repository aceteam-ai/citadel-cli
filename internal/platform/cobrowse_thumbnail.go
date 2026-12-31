package platform

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsemask"
	"golang.org/x/image/draw"
)

const (
	thumbnailMaxWidth = 320
	thumbnailMaxBytes = 25 * 1024
	thumbnailBudget   = 2 * time.Second
)

// ThumbnailTarget captures the same masked page as ScreenshotTarget. It is a
// passive read: this path never calls markAction or changes the idle clock.
func (m *CobrowseSessionManager) ThumbnailTarget(id, target string) (string, CobrowseTarget, error) {
	ctx, cancel := context.WithTimeout(context.Background(), thumbnailBudget)
	defer cancel()
	s, err := m.sessionForAction(id)
	if err != nil {
		return "", CobrowseTarget{}, err
	}
	p, info, err := s.pinReadCtx(ctx, target)
	if err != nil {
		return "", info, err
	}
	if err := p.check(); err != nil {
		return "", info, err
	}
	conn, err := openCDPConn(ctx, p)
	if err != nil {
		return "", info, err
	}
	defer conn.Close()
	if _, err := cobrowsemask.Install(conn.Call); err != nil {
		return "", info, err
	}
	if err := p.check(); err != nil {
		return "", info, err
	}
	res, err := conn.Call("Page.captureScreenshot", map[string]any{"format": "jpeg", "quality": 50})
	if err != nil {
		return "", info, err
	}
	if err := p.check(); err != nil {
		return "", info, err
	}
	raw, _ := res["data"].(string)
	encoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(encoded) == 0 {
		return "", info, fmt.Errorf("invalid thumbnail capture")
	}
	thumbnail, err := clampThumbnail(encoded)
	if err != nil {
		return "", info, err
	}
	if err := p.check(); err != nil {
		return "", info, err
	}
	return base64.StdEncoding.EncodeToString(thumbnail), info, nil
}

// clampThumbnail enforces the width, quality and byte caps after capture. A
// noisy page is progressively reduced until its JPEG fits the inline budget.
func clampThumbnail(raw []byte) ([]byte, error) {
	src, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	bounds := src.Bounds()
	if bounds.Dx() <= 0 || bounds.Dy() <= 0 {
		return nil, fmt.Errorf("empty thumbnail image")
	}
	width := min(bounds.Dx(), thumbnailMaxWidth)
	for width >= 16 {
		height := max(1, int(math.Round(float64(bounds.Dy())*float64(width)/float64(bounds.Dx()))))
		dst := image.NewRGBA(image.Rect(0, 0, width, height))
		draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, bounds, draw.Src, nil)
		var out bytes.Buffer
		if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 50}); err != nil {
			return nil, err
		}
		if out.Len() < thumbnailMaxBytes {
			return out.Bytes(), nil
		}
		width /= 2
	}
	return nil, fmt.Errorf("thumbnail exceeds inline limit")
}
