package podcast

import (
	"os"
	"path/filepath"
	"testing"

	"pod/pkg/episode"
	"pod/pkg/types"
)

func queueFixture(t *testing.T) (root, podDir string) {
	t.Helper()
	root = t.TempDir()
	podDir = filepath.Join(root, "Show")
	if err := os.MkdirAll(podDir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ep1.mp3", "ep2.mp3"} {
		if err := os.WriteFile(filepath.Join(podDir, name), []byte("audio"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return root, podDir
}

func TestEnqueuePodcastIsIdempotent(t *testing.T) {
	t.Parallel()
	_, podDir := queueFixture(t)

	n, err := EnqueuePodcast(podDir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("first enqueue added %d, want 2", n)
	}

	n, err = EnqueuePodcast(podDir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("re-enqueueing the same episodes added %d, want 0", n)
	}

	entries, err := episode.ReadQueue(podDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("queue holds %d entries, want 2: %v", len(entries), entries)
	}
}

func TestClearPodcastQueueEmptiesIt(t *testing.T) {
	t.Parallel()
	_, podDir := queueFixture(t)
	if _, err := EnqueuePodcast(podDir); err != nil {
		t.Fatal(err)
	}
	if err := ClearPodcastQueue(podDir); err != nil {
		t.Fatal(err)
	}
	entries, err := episode.ReadQueue(podDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("queue still holds %v", entries)
	}
}

// The reported total counts podcasts that had a queue file, including ones
// whose queue was already empty. Changing that would quietly change what the
// number on screen means.
func TestClearAllQueuesCountsQueueFilesNotEntries(t *testing.T) {
	t.Parallel()
	root, podDir := queueFixture(t)
	emptyDir := filepath.Join(root, "Empty")
	if err := os.MkdirAll(emptyDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, "ep.mp3"), []byte("audio"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := EnqueuePodcast(podDir); err != nil {
		t.Fatal(err)
	}
	if err := ClearPodcastQueue(emptyDir); err != nil {
		t.Fatal(err)
	}

	lib := Open(Config{PodcastsDir: root}, nil, nil)
	cleared, err := lib.ClearAllQueues()
	if err != nil {
		t.Fatal(err)
	}
	if cleared != 2 {
		t.Errorf("cleared %d, want 2 (both podcasts have a queue file)", cleared)
	}
}

func TestQueueItemsAcrossLibraryAndByTarget(t *testing.T) {
	t.Parallel()
	root, podDir := queueFixture(t)
	if _, err := EnqueuePodcast(podDir); err != nil {
		t.Fatal(err)
	}
	lib := Open(Config{PodcastsDir: root}, nil, nil)

	all, err := lib.QueueItems("")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("library queue holds %d items, want 2", len(all))
	}
	for _, it := range all {
		if it.PodcastDir != podDir || it.AudioPath == "" {
			t.Errorf("item not located: %+v", it)
		}
	}

	byPodcast, err := lib.QueueItems("Show")
	if err != nil {
		t.Fatal(err)
	}
	if len(byPodcast) != 2 {
		t.Errorf("targeting the podcast gave %d items, want 2", len(byPodcast))
	}
}

func TestQueueItemsRejectsAnEpisodeThatIsNotQueued(t *testing.T) {
	t.Parallel()
	root, podDir := queueFixture(t)
	lib := Open(Config{PodcastsDir: root}, nil, nil)
	if _, err := lib.QueueItems(filepath.Join(podDir, "ep1.mp3")); err == nil {
		t.Error("expected an error for an episode that is not in the queue")
	}
}

func TestQueueFilenameIsRelativeInsideThePodcast(t *testing.T) {
	t.Parallel()
	if got := QueueFilename("/lib/Show", "/lib/Show/ep1.mp3"); got != "ep1.mp3" {
		t.Errorf("got %q, want %q", got, "ep1.mp3")
	}
	if got := QueueFilename("/lib/Show", "/lib/Show/sub/ep1.mp3"); got != filepath.Join("sub", "ep1.mp3") {
		t.Errorf("nested episode: got %q", got)
	}
	// Outside the podcast directory, only the base name is meaningful.
	if got := QueueFilename("/lib/Show", "/elsewhere/ep1.mp3"); got != "ep1.mp3" {
		t.Errorf("outside the podcast: got %q", got)
	}
}

func markPodcastTestEpisodeClean(t *testing.T, audioPath string) {
	t.Helper()
	st := episode.GetOrCreateEpisodeStatus(audioPath)
	st.Status = types.StateDone
	if err := episode.SaveEpisodeStatus(episode.StatusPathFor(audioPath), st); err != nil {
		t.Fatal(err)
	}
	base := audioPath[:len(audioPath)-len(filepath.Ext(audioPath))]
	transcript := `{"text":"This episode contains a full transcript with plenty of speech text for testing."}`
	if err := os.WriteFile(base+".transcript.json", []byte(transcript), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestEnqueuePodcastSkipsArchivedCleanAndAllAdsEpisodes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	podDir := filepath.Join(root, "Show")
	if err := os.MkdirAll(filepath.Join(podDir, "archive"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(podDir, "2026"), 0755); err != nil {
		t.Fatal(err)
	}

	writeFile := func(path string) string {
		if err := os.WriteFile(path, []byte("audio"), 0644); err != nil {
			t.Fatal(err)
		}
		return path
	}

	activeUncleaned := writeFile(filepath.Join(podDir, "active.mp3"))
	nestedLegacy := writeFile(filepath.Join(podDir, "2026", "nested.mp3"))
	cleanEp := writeFile(filepath.Join(podDir, "clean.mp3"))
	archivedStatusEp := writeFile(filepath.Join(podDir, "status_archived.mp3"))
	manifestArchivedEp := writeFile(filepath.Join(podDir, "manifest_archived.mp3"))
	allAdsEp := writeFile(filepath.Join(podDir, "all_ads.mp3"))
	writeFile(filepath.Join(podDir, "archive", "in_archive_dir.mp3"))

	markPodcastTestEpisodeClean(t, cleanEp)

	stArch := episode.GetOrCreateEpisodeStatus(archivedStatusEp)
	stArch.Status = types.StateArchived
	if err := episode.SaveEpisodeStatus(episode.StatusPathFor(archivedStatusEp), stArch); err != nil {
		t.Fatal(err)
	}

	stAllAds := episode.GetOrCreateEpisodeStatus(allAdsEp)
	stAllAds.Status = types.StateAllAds
	if err := episode.SaveEpisodeStatus(episode.StatusPathFor(allAdsEp), stAllAds); err != nil {
		t.Fatal(err)
	}

	if err := AddOrUpdateArchivedEpisode(podDir, ArchivedEpisode{
		Filename: filepath.Base(manifestArchivedEp),
		Title:    "Archived In Manifest",
	}); err != nil {
		t.Fatal(err)
	}

	// Pre-populate legacy bare filename for nested episode to confirm deduplication.
	episode.AddToQueue(podDir, filepath.Base(nestedLegacy))

	n, err := EnqueuePodcast(podDir)
	if err != nil {
		t.Fatalf("EnqueuePodcast: %v", err)
	}
	if n != 1 {
		t.Fatalf("added %d episodes, want 1 (only active.mp3)", n)
	}

	entries, err := episode.ReadQueue(podDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0] != "nested.mp3" || entries[1] != filepath.Base(activeUncleaned) {
		t.Fatalf("queue entries = %v, want [nested.mp3 active.mp3]", entries)
	}
}

func TestLibraryQueuePodcastsExcludesConfiguredArchiveDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	activeDir := filepath.Join(root, "ActiveShow")
	coldArchive := filepath.Join(root, "cold_storage")
	archivedShow := filepath.Join(coldArchive, "ArchivedShow")
	for _, dir := range []string{activeDir, archivedShow} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ep.mp3"), []byte("audio"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	lib := Open(Config{PodcastsDir: root}, nil, nil).WithArchive(ArchiveOptions{
		Enabled: true,
		Dir:     coldArchive,
	})

	podcasts := lib.QueuePodcasts()
	if len(podcasts) != 1 || podcasts[0].FolderName != "ActiveShow" {
		t.Fatalf("QueuePodcasts = %+v, want only ActiveShow", podcasts)
	}

	added, err := lib.EnqueueUncleanedPodcast(archivedShow)
	if err != nil {
		t.Fatalf("EnqueueUncleanedPodcast on archive dir: %v", err)
	}
	if added != 0 {
		t.Fatalf("expected 0 added from configured archive dir, got %d", added)
	}
}

func TestPendingUncleanedItemsDoesNotModifyQueue(t *testing.T) {
	t.Parallel()
	root, podDir := queueFixture(t)
	episode.AddToQueue(podDir, "ep1.mp3")

	lib := Open(Config{PodcastsDir: root}, nil, nil)
	podcasts := lib.QueuePodcasts()
	if len(podcasts) != 1 {
		t.Fatalf("expected 1 podcast, got %d", len(podcasts))
	}

	pending, err := lib.PendingUncleanedItems(podcasts[0])
	if err != nil {
		t.Fatalf("PendingUncleanedItems: %v", err)
	}
	if len(pending) != 1 || pending[0].Filename != "ep2.mp3" {
		t.Fatalf("pending = %+v, want [ep2.mp3]", pending)
	}

	entries, err := episode.ReadQueue(podDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0] != "ep1.mp3" {
		t.Fatalf("queue modified by PendingUncleanedItems: %v", entries)
	}
}
