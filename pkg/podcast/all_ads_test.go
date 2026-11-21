package podcast

import (
	"os"
	"path/filepath"
	"testing"

	"pod/pkg/episode"
	"pod/pkg/types"
)

func TestSiteEpisodesOmitAllAdEpisodes(t *testing.T) {
	dir := t.TempDir()
	var metas []LocalEpisodeMeta
	for _, name := range []string{"promo.mp3", "real.mp3"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
			t.Fatal(err)
		}
		var meta LocalEpisodeMeta
		meta.Filename = name
		meta.Title = name
		metas = append(metas, meta)
	}
	if err := episode.UpdateEpisodeStatus(filepath.Join(dir, "promo.mp3"), func(st *types.EpisodeStatusFile) {
		st.Status = types.StateAllAds
	}); err != nil {
		t.Fatal(err)
	}
	got := siteEpisodes(dir, metas)
	if len(got) != 1 || got[0].Filename != "real.mp3" {
		t.Fatalf("want only real.mp3, got %+v", got)
	}
	if !episode.IsEpisodeCompleted(filepath.Join(dir, "promo.mp3")) {
		t.Error("an all-ads episode must count as processed so the queue drops it")
	}
}
