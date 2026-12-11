package commands

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"strings"

	"james/hem/pkg/protocol"
)

const avatarPrefix = "data:image/png;base64,"

func (e *Executor) avatarCommand(verb string, args []string) *protocol.Response {
	switch {
	case verb == "list" && len(args) == 0:
		versions, err := e.store.AvatarVersions()
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("list avatars: %v", err))
		}
		return protocol.OKResponse(versions)
	case verb == "show" && len(args) == 1:
		photo, err := e.store.Avatar(args[0])
		if err != nil {
			return protocol.ErrResponse(fmt.Sprintf("read avatar: %v", err))
		}
		return protocol.OKResponse(map[string]string{"photo": photo})
	case verb == "set" && len(args) == 2 && args[0] != "":
		id := args[0]
		if id != "user" {
			session, err := e.store.GetSession(id)
			if err != nil {
				return protocol.ErrResponse(fmt.Sprintf("load avatar session: %v", err))
			}
			if session == nil {
				return protocol.ErrResponse("avatar session not found")
			}
		}
		var photo, version string
		if args[1] != "" {
			normalized, err := normalizeAvatar(args[1])
			if err != nil {
				return protocol.ErrResponse(err.Error())
			}
			photo = avatarPrefix + base64.StdEncoding.EncodeToString(normalized)
			version = fmt.Sprintf("%x", sha256.Sum256(normalized))
		}
		if err := e.store.SetAvatar(id, photo, version); err != nil {
			return protocol.ErrResponse(fmt.Sprintf("save avatar: %v", err))
		}
		e.publishEvent(&protocol.Response{Status: protocol.StatusOK, Event: "avatars_changed"})
		return protocol.OKResponse(map[string]string{"version": version})
	default:
		return protocol.ErrResponse("usage: list avatar, show avatar ID, or set avatar ID PNG_DATA_URL")
	}
}

func normalizeAvatar(photo string) ([]byte, error) {
	encoded, ok := strings.CutPrefix(photo, avatarPrefix)
	if !ok || len(photo) > 100000 {
		return nil, fmt.Errorf("avatar must be a PNG data URL of at most 100,000 bytes")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("avatar contains invalid base64")
	}
	config, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil || config.Width < 1 || config.Height < 1 || config.Width > 128 || config.Height > 128 {
		return nil, fmt.Errorf("avatar must be a valid PNG no larger than 128 × 128 pixels")
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("avatar contains invalid PNG data")
	}
	normalized := image.NewNRGBA(img.Bounds())
	draw.Draw(normalized, normalized.Bounds(), img, img.Bounds().Min, draw.Src)
	var clean bytes.Buffer
	if err := png.Encode(&clean, normalized); err != nil {
		return nil, fmt.Errorf("could not normalize avatar: %w", err)
	}
	return clean.Bytes(), nil
}
