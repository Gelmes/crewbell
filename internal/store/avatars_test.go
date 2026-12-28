package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func makeTestPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestAgentSlug(t *testing.T) {
	cases := map[string]string{
		"Ken Johnson":   "ken-johnson",
		"Tel Aviv":      "tel-aviv",
		"Gemma-Thumbs":  "gemma-thumbs",
		"  Linc  Neon ": "linc-neon",
		"api":           "api",
		"":              "",
	}
	for in, want := range cases {
		if got := AgentSlug(in); got != want {
			t.Errorf("AgentSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAvatarCRUDAndValidation(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	ag, err := st.CreateAgent(ctx, Agent{CanonicalName: "Ken Johnson", Space: "projects"})
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	if ag.AvatarHash != "" || ag.AvatarURL != "" {
		t.Fatalf("expected empty avatar initially, got %+v", ag)
	}

	// Reject non-image (SVG/HTML)
	if _, _, err := DecodeAvatarInput("data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte("<svg></svg>"))); err == nil {
		t.Fatal("expected SVG to be rejected")
	}

	pngBytes := makeTestPNG(t, color.RGBA{200, 75, 36, 255})
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	decoded, ct, err := DecodeAvatarInput(dataURL)
	if err != nil || ct != "image/png" || !bytes.Equal(decoded, pngBytes) {
		t.Fatalf("DecodeAvatarInput failed: ct=%q err=%v", ct, err)
	}

	updated, err := st.SetAgentAvatar(ctx, ag.ID, decoded)
	if err != nil {
		t.Fatalf("SetAgentAvatar: %v", err)
	}
	if updated.AvatarHash == "" || updated.AvatarURL == "" {
		t.Fatalf("expected avatar_hash and avatar_url to be populated, got %+v", updated)
	}

	av, err := st.GetAgentAvatar(ag.ID)
	if err != nil {
		t.Fatalf("GetAgentAvatar: %v", err)
	}
	if av.ContentType != "image/png" || !bytes.Equal(av.Data, pngBytes) {
		t.Fatalf("unexpected stored avatar: ct=%q len=%d", av.ContentType, len(av.Data))
	}

	if err := st.DeleteAgentAvatar(ctx, ag.ID); err != nil {
		t.Fatalf("DeleteAgentAvatar: %v", err)
	}
	if _, err := st.GetAgentAvatar(ag.ID); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
	afterDel, _ := st.GetAgent(ag.ID)
	if afterDel.AvatarHash != "" || afterDel.AvatarURL != "" {
		t.Fatalf("expected cleared avatar metadata, got %+v", afterDel)
	}
}

func TestImportAvatarsFromDir(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	ken, _ := st.CreateAgent(ctx, Agent{CanonicalName: "Ken Johnson", Space: "projects"})
	tlv, _ := st.CreateAgent(ctx, Agent{CanonicalName: "Tel Aviv", Space: "projects"})
	_, _ = st.CreateAgent(ctx, Agent{CanonicalName: "No Picture Yet", Space: "projects"})

	dir := t.TempDir()
	png1 := makeTestPNG(t, color.RGBA{10, 120, 200, 255})
	png2 := makeTestPNG(t, color.RGBA{20, 180, 90, 255})
	if err := os.WriteFile(filepath.Join(dir, "ken-johnson.png"), png1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tel-aviv.png"), png2, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stranger.png"), png1, 0o644); err != nil {
		t.Fatal(err)
	}

	// Dry run should not persist
	dryRep, err := st.ImportAvatarsFromDir(ctx, dir, false, true)
	if err != nil {
		t.Fatalf("dry run import: %v", err)
	}
	if len(dryRep.Imported) != 2 || len(dryRep.UnmatchedFiles) != 1 || len(dryRep.MissingAgents) != 1 {
		t.Fatalf("unexpected dry run report: %+v", dryRep)
	}
	if _, err := st.GetAgentAvatar(ken.ID); err != ErrNotFound {
		t.Fatalf("dry run should not have stored avatar")
	}

	// Real import
	rep, err := st.ImportAvatarsFromDir(ctx, dir, false, false)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if len(rep.Imported) != 2 {
		t.Fatalf("expected 2 imported, got %+v", rep)
	}
	if _, err := st.GetAgentAvatar(ken.ID); err != nil {
		t.Fatalf("expected ken avatar: %v", err)
	}
	if _, err := st.GetAgentAvatar(tlv.ID); err != nil {
		t.Fatalf("expected tel-aviv avatar: %v", err)
	}

	// Second import without overwrite should skip both
	rep2, err := st.ImportAvatarsFromDir(ctx, dir, false, false)
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if len(rep2.Imported) != 0 || len(rep2.Skipped) != 2 {
		t.Fatalf("expected 0 imported and 2 skipped, got %+v", rep2)
	}
}
