package commands

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"testing"

	"james/hem/pkg/protocol"
	"james/hem/pkg/store"
)

func TestAvatarLifecycle(t *testing.T) {
	e := newHierarchyExecutor(t)
	if err := e.store.AddMoneypenny(&store.Moneypenny{Name: "mp", TransportType: store.TransportFIFO}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.TrackSession("agent", "mp"); err != nil {
		t.Fatal(err)
	}
	photo := func(size int) string {
		img := image.NewNRGBA(image.Rect(0, 0, size, size))
		img.Set(0, 0, color.NRGBA{R: 200, A: 255})
		var data bytes.Buffer
		if err := png.Encode(&data, img); err != nil {
			t.Fatal(err)
		}
		return avatarPrefix + base64.StdEncoding.EncodeToString(data.Bytes())
	}
	set := func(id, value string, want string) {
		t.Helper()
		if resp := e.Dispatch("set", "avatar", []string{id, value}); resp.Status != want {
			t.Fatalf("set avatar for %s: %+v", id, resp)
		}
	}
	imageData := photo(128)
	set("missing", imageData, protocol.StatusError)
	set("agent", imageData, protocol.StatusOK)
	set("user", imageData, protocol.StatusOK)
	set("user", photo(129), protocol.StatusError)
	if resp := e.dispatch("show", "avatar", []string{"user"}, "agent"); resp.Status != protocol.StatusError {
		t.Fatalf("gadget could read operator photo: %+v", resp)
	}
	if resp := e.Dispatch("show", "avatar", []string{"user"}); resp.Status != protocol.StatusOK || !bytes.Contains(resp.Data, []byte(avatarPrefix)) {
		t.Fatalf("operator avatar not saved: status %s", resp.Status)
	}
	if err := e.store.DeleteTrackedSession("agent"); err != nil {
		t.Fatal(err)
	}
	set("user", "", protocol.StatusOK)
	var versions map[string]string
	resp := e.Dispatch("list", "avatar", nil)
	if err := json.Unmarshal(resp.Data, &versions); err != nil || len(versions) != 1 || versions["user"] != "" {
		t.Fatalf("avatar catalog after removal: %s (%v)", resp.Data, err)
	}
	if _, ok := versions["user"]; !ok {
		t.Fatal("removal must suppress a legacy browser photo")
	}
}
