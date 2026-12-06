package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"pod/pkg/episode"
	"pod/pkg/podcast"
	"pod/pkg/types"
	"pod/pkg/util"
)

func TestQueueRescan_CLIHelpParsing(t *testing.T) {
	t.Parallel()
	var action string
	var opts CLIOptions
	app := buildCLIApp(&action, &opts)

	if err := app.Execute([]string{"queue", "rescan", "pod-1", "--dry-run", "--quiet"}); err != nil {
		t.Fatalf("expected queue rescan to parse: %v", err)
	}
	if action != "queue" || opts.QueueSubcmd != "rescan" {
		t.Fatalf("expected action=queue, subcmd=rescan, got action=%s, subcmd=%s", action, opts.QueueSubcmd)
	}
	if !opts.DryRun || !opts.Quiet {
		t.Fatalf("expected dry-run and quiet true, got dryRun=%v quiet=%v", opts.DryRun, opts.Quiet)
	}
	if len(opts.Args) != 1 || opts.Args[0] != "pod-1" {
		t.Fatalf("expected args ['pod-1'], got %v", opts.Args)
	}
}

func TestQueueRunRescan_DryRunLeavesDiskUntouchedAndSkipsArchived(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	podDir, paths := createTestPodcastWithEpisodes(t, root, "ShowA", []string{
		"Already Queued",
		"Needs Rescan",
		"Already Clean",
		"Status Archived",
		"Manifest Archived",
	})

	episode.AddToQueue(podDir, filepath.Base(paths[0]))
	markEpisodeClean(t, paths[2])

	stArch := episode.GetOrCreateEpisodeStatus(paths[3])
	stArch.Status = types.StateArchived
	if err := episode.SaveEpisodeStatus(episode.StatusPathFor(paths[3]), stArch); err != nil {
		t.Fatal(err)
	}

	if err := podcast.AddOrUpdateArchivedEpisode(podDir, podcast.ArchivedEpisode{
		Filename: filepath.Base(paths[4]),
		Title:    "Manifest Archived",
	}); err != nil {
		t.Fatal(err)
	}

	// Add archive subdir inside the show and a custom configured archive_dir at root.
	showArchive := filepath.Join(podDir, "archive")
	if err := os.MkdirAll(showArchive, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(showArchive, "in_subdir.mp3"), []byte("cold"), 0644); err != nil {
		t.Fatal(err)
	}
	customArchive := filepath.Join(root, "hdd_cold")
	if err := os.MkdirAll(filepath.Join(customArchive, "OldShow"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customArchive, "OldShow", "old.mp3"), []byte("cold"), 0644); err != nil {
		t.Fatal(err)
	}

	before := queueTree(t, root)

	var buf bytes.Buffer
	cfg := Config{PodcastsDir: root}
	cfg.ArchiveEnabled = true
	cfg.ArchiveDir = customArchive
	cli := CLIOptions{
		QueueSubcmd: "rescan",
		ProcOptions: ProcOptions{DryRun: true},
		Out:         &buf,
		Err:         &buf,
	}
	if err := runQueueCommand(cfg, cli); err != nil {
		t.Fatalf("runQueueCommand rescan --dry-run failed: %v", err)
	}

	if !reflect.DeepEqual(before, queueTree(t, root)) {
		t.Fatal("dry-run rescan modified files on disk")
	}

	out := buf.String()
	queuedName := filepath.Base(paths[0])
	rescanName := filepath.Base(paths[1])
	cleanName := filepath.Base(paths[2])
	statusArchName := filepath.Base(paths[3])
	manifestArchName := filepath.Base(paths[4])

	if !strings.Contains(out, "[dry-run] Would queue for AdR:") || !strings.Contains(out, rescanName) {
		t.Errorf("expected dry-run to report queueing %s, got:\n%s", rescanName, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "[dry-run] Would queue for AdR:") && strings.Contains(line, queuedName) {
			t.Errorf("already-queued episode should not be listed as Would queue, got line: %s", line)
		}
	}
	if !strings.Contains(out, "[dry-run] Would process ad removal for:") || !strings.Contains(out, queuedName) {
		t.Errorf("expected dry-run to report processing %s, got:\n%s", queuedName, out)
	}
	for _, excluded := range []string{cleanName, statusArchName, manifestArchName, "in_subdir.mp3", "old.mp3"} {
		if strings.Contains(out, excluded) {
			t.Errorf("expected excluded episode %s not to appear in output, got:\n%s", excluded, out)
		}
	}
}

func TestQueueRunRescan_EnqueuesUncleanedAndRunsQueue(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	podDir, paths := createTestPodcastWithEpisodes(t, root, "ShowRun", []string{
		"Uncleaned Ep",
		"Clean Ep",
		"Archived Ep",
	})

	markEpisodeClean(t, paths[1])
	if err := podcast.AddOrUpdateArchivedEpisode(podDir, podcast.ArchivedEpisode{
		Filename: filepath.Base(paths[2]),
		Title:    "Archived Ep",
	}); err != nil {
		t.Fatal(err)
	}

	// Lock the uncleaned episode so ProcessQueuedTarget attempts it and fails fast
	// without invoking external ffmpeg/whisper services, proving it was enqueued and run.
	lock, err := util.AcquireFileLock(paths[0])
	if err != nil || lock == nil {
		t.Fatalf("acquire lock: %v", err)
	}
	defer lock.Release()

	var buf bytes.Buffer
	cfg := Config{PodcastsDir: root}
	cli := CLIOptions{
		QueueSubcmd: "rescan",
		ProcOptions: ProcOptions{WhisperEngine: "local"},
		Out:         &buf,
		Err:         &buf,
	}
	runErr := runQueueCommand(cfg, cli)
	if runErr == nil {
		t.Fatal("expected locked episode processing to return an error")
	}

	entries, err := episode.ReadQueue(podDir)
	if err != nil {
		t.Fatalf("ReadQueue: %v", err)
	}
	wantName := filepath.Base(paths[0])
	if len(entries) != 1 || entries[0] != wantName {
		t.Fatalf("queue entries = %v, want [%s]", entries, wantName)
	}

	out := buf.String()
	if !strings.Contains(out, "Rescan added 1 uncleaned episode(s)") {
		t.Errorf("expected rescan summary in output, got:\n%s", out)
	}
	if !strings.Contains(out, "Processing queued episode:") {
		t.Errorf("expected queue run to process newly queued episode, got:\n%s", out)
	}
}

func TestQueueRunRescan_ScopedToSinglePodcast(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	podA, pathsA := createTestPodcastWithEpisodes(t, root, "PodA", []string{"EpA"})
	podB, _ := createTestPodcastWithEpisodes(t, root, "PodB", []string{"EpB"})

	lockA, err := util.AcquireFileLock(pathsA[0])
	if err != nil || lockA == nil {
		t.Fatalf("lock: %v", err)
	}
	defer lockA.Release()

	var buf bytes.Buffer
	cfg := Config{PodcastsDir: root}
	cli := CLIOptions{
		QueueSubcmd: "rescan",
		Args:        []string{"PodA"},
		ProcOptions: ProcOptions{Quiet: true, WhisperEngine: "local"},
		Out:         &buf,
		Err:         &buf,
	}
	if err := runQueueCommand(cfg, cli); err == nil {
		t.Fatal("expected locked episode error")
	}

	entriesA, err := episode.ReadQueue(podA)
	if err != nil || len(entriesA) != 1 {
		t.Fatalf("PodA queue = %v, err = %v; want 1 entry", entriesA, err)
	}
	entriesB, err := episode.ReadQueue(podB)
	if err != nil || len(entriesB) != 0 {
		t.Fatalf("PodB queue = %v, err = %v; want empty", entriesB, err)
	}
}

func TestQueueRunRescan_SingleCleanEpisodeReturnsNil(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	_, paths := createTestPodcastWithEpisodes(t, root, "SingleShow", []string{"Clean Ep"})
	markEpisodeClean(t, paths[0])

	var buf bytes.Buffer
	cfg := Config{PodcastsDir: root}
	cli := CLIOptions{
		QueueSubcmd: "rescan",
		Args:        []string{paths[0]},
		Out:         &buf,
		Err:         &buf,
	}
	if err := runQueueCommand(cfg, cli); err != nil {
		t.Fatalf("expected nil error for single clean episode rescan, got: %v", err)
	}
	if !strings.Contains(buf.String(), "does not need ad removal") {
		t.Errorf("expected informative message, got:\n%s", buf.String())
	}
}

func TestQueueRunRescan_SurfacesCorruptQueue(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	podDir, _ := createTestPodcastWithEpisodes(t, root, "BrokenShow", []string{"Ep"})
	qPath := filepath.Join(podDir, "queue.json")
	if err := os.WriteFile(qPath, []byte("not-json"), 0644); err != nil {
		t.Fatal(err)
	}

	for _, dryRun := range []bool{false, true} {
		var buf bytes.Buffer
		cli := CLIOptions{
			QueueSubcmd: "rescan",
			ProcOptions: ProcOptions{DryRun: dryRun, Quiet: true},
			Out:         &buf,
			Err:         &buf,
		}
		if err := runQueueCommand(Config{PodcastsDir: root}, cli); err == nil {
			t.Errorf("dryRun=%v hid corrupt queue", dryRun)
		}
	}
	data, _ := os.ReadFile(qPath)
	if string(data) != "not-json" {
		t.Fatal("corrupt queue was overwritten")
	}
}
