package podcast

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"pod/pkg/episode"
	"pod/pkg/util"
)

// QueueItem is one episode waiting for ad removal. It carries where the audio
// is and enough identity to name it back to the user; Priority is filled in by
// SortQueueItems.
//
// ResolutionError records an entry whose audio could not be located, so a
// listing can show the problem rather than dropping the row.
type QueueItem struct {
	PodcastID       string  `json:"podcast_id"`
	EpisodeID       string  `json:"episode_id"`
	Title           string  `json:"title"`
	AudioPath       string  `json:"audio_path"`
	PodcastDir      string  `json:"podcast_dir"`
	Filename        string  `json:"filename"`
	DurationSec     float64 `json:"duration_sec"`
	PublishedAt     string  `json:"published_at,omitempty"`
	ResolutionError string  `json:"resolution_error,omitempty"`
	Priority        int     `json:"priority"`
}

// QueueFilename is how an episode is recorded in a podcast's queue: relative
// to the podcast directory when it sits inside it, and the bare base name
// otherwise.
func QueueFilename(podDir, audioPath string) string {
	rel, err := filepath.Rel(podDir, audioPath)
	if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rel
	}
	return filepath.Base(audioPath)
}

// queueEntryMatchesAudio reports whether a queue entry names a given audio file.
func queueEntryMatchesAudio(podDir, queuedFilename, audioPath string) bool {
	path, err := episode.ResolveQueueAudioPath(podDir, queuedFilename)
	return err == nil && filepath.Clean(path) == filepath.Clean(audioPath)
}

// SortQueueItems orders items by ad-removal priority, highest first, keeping
// equal priorities in their original order.
func SortQueueItems(items []QueueItem) {
	for i := range items {
		items[i].Priority = EpisodePriority(items[i].PodcastDir, items[i].AudioPath)
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Priority > items[j].Priority })
}

// QueuePodcasts lists the library's podcasts without assigning short IDs, so
// that reading the queue never writes to a podcast's configuration.
func (l *Library) QueuePodcasts() []PodcastDirEntry {
	entries := ScanPodcastDirsReadOnly(l.cfg.PodcastsDir)
	if l == nil || strings.TrimSpace(l.archive.Dir) == "" {
		return entries
	}
	filtered := make([]PodcastDirEntry, 0, len(entries))
	for _, e := range entries {
		if !isUnderArchiveDir(e.Dir, l.archive.Dir) {
			filtered = append(filtered, e)
		}
	}
	return filtered
}

// PodcastQueue returns the ad-removal queue of one podcast.
func PodcastQueue(p PodcastDirEntry) ([]QueueItem, error) {
	filenames, err := episode.ReadQueue(p.Dir)
	if err != nil {
		return nil, err
	}
	var list []QueueItem
	for _, fn := range filenames {
		mp3Path, err := episode.ResolveQueueAudioPath(p.Dir, fn)
		if err != nil {
			return nil, fmt.Errorf("queue %s: %w", p.Dir, err)
		}
		title := EpisodeTitleFromPath(mp3Path)
		if title == "" {
			title = util.StripExt(fn)
		}
		list = append(list, QueueItem{
			PodcastID:  p.ShortID,
			EpisodeID:  EpisodeShortIDReadOnly(p.Dir, p.ShortID, mp3Path),
			Title:      title,
			AudioPath:  mp3Path,
			PodcastDir: p.Dir,
			Filename:   fn,
		})
	}
	return list, nil
}

// QueueItems returns the ad-removal queue across the library, or just the
// part of it that target names — a podcast, or a single queued episode.
func (l *Library) QueueItems(target string) ([]QueueItem, error) {
	if target == "" {
		var all []QueueItem
		for _, p := range l.QueuePodcasts() {
			items, err := PodcastQueue(p)
			if err != nil {
				return nil, err
			}
			all = append(all, items...)
		}
		return all, nil
	}

	res, err := l.ResolveQueueTarget(target)
	if err != nil {
		return nil, err
	}
	switch {
	case res.IsPodcast():
		return PodcastQueue(PodcastDirEntry{
			Dir:        res.Podcast.Dir,
			FolderName: res.Podcast.FolderName,
			Title:      res.Podcast.Title,
			ShortID:    res.Podcast.ShortID,
		})
	case res.IsEpisode():
		return l.queuedEpisode(res)
	}
	return nil, fmt.Errorf("unrecognized target %q", target)
}

func (l *Library) queuedEpisode(res *ResolvedID) ([]QueueItem, error) {
	items, err := PodcastQueue(PodcastDirEntry{
		Dir:        res.Episode.PodcastDir,
		FolderName: filepath.Base(res.Episode.PodcastDir),
		Title:      res.Episode.PodcastTitle,
		ShortID:    res.Episode.PodcastShortID,
	})
	if err != nil {
		return nil, err
	}
	var matched []QueueItem
	for _, it := range items {
		if queueEntryMatchesAudio(it.PodcastDir, it.Filename, res.Episode.Path) {
			matched = append(matched, it)
		}
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf("episode %q [%s] is not in the AdR queue", res.Episode.Filename, res.Episode.ShortID)
	}
	return matched, nil
}

// ResolveQueueTarget turns a query into the podcast or queued episode it
// names. It differs from Resolve in that episodes are matched only among
// queue-eligible audio, and no short ID is assigned as a side effect.
func (l *Library) ResolveQueueTarget(query string) (*ResolvedID, error) {
	podcasts := l.QueuePodcasts()
	matchedPod, err := MatchLocalPodcasts(podcasts, query)
	if err != nil {
		if errors.Is(err, ErrAmbiguousPodcast) {
			return nil, err
		}
	} else if matchedPod != nil {
		return &ResolvedID{
			Type: ResolvedTypePodcast,
			Podcast: &ResolvedPodcast{
				Dir:        matchedPod.Dir,
				Title:      matchedPod.Title,
				ShortID:    matchedPod.ShortID,
				FolderName: matchedPod.FolderName,
			},
		}, nil
	}

	matches := matchQueueEpisodes(podcasts, query)
	if len(matches) == 1 {
		return matches[0], nil
	}
	return nil, fmt.Errorf("queue target %q matches %d episodes; use a unique ID or path", query, len(matches))
}

func matchQueueEpisodes(podcasts []PodcastDirEntry, query string) []*ResolvedID {
	var matches []*ResolvedID
	for _, p := range podcasts {
		for _, path := range util.FindMP3Files(p.Dir) {
			if !episode.IsQueueAudioPath(path) {
				continue
			}
			id := EpisodeShortIDReadOnly(p.Dir, p.ShortID, path)
			title := EpisodeTitleFromPath(path)
			if !strings.EqualFold(query, id) && query != path && query != filepath.Base(path) &&
				query != title && query != QueueFilename(p.Dir, path) {
				continue
			}
			matches = append(matches, &ResolvedID{
				Type: ResolvedTypeEpisode,
				Episode: &ResolvedEpisode{
					Path:           path,
					Filename:       filepath.Base(path),
					ShortID:        id,
					Title:          title,
					PodcastDir:     p.Dir,
					PodcastTitle:   p.Title,
					PodcastShortID: p.ShortID,
				},
			})
		}
	}
	return matches
}

// EnqueuePodcast adds every uncleaned, non-archived episode of a podcast to
// its ad-removal queue, skipping those already queued, and returns how many
// were added.
func EnqueuePodcast(podDir string) (int, error) {
	return enqueuePodcastWithArchive(podDir, "")
}

// EnqueueUncleanedPodcast adds every uncleaned, non-archived episode of podDir
// to its ad-removal queue, respecting the library's configured archive dir.
func (l *Library) EnqueueUncleanedPodcast(podDir string) (int, error) {
	archiveDir := ""
	if l != nil {
		archiveDir = l.archive.Dir
	}
	return enqueuePodcastWithArchive(podDir, archiveDir)
}

// IsEpisodeUncleanedOnDisk reports whether an episode on disk is eligible for
// ad removal, not archived, and not yet clean.
func (l *Library) IsEpisodeUncleanedOnDisk(podDir, mp3Path string) bool {
	if !episode.IsQueueAudioPath(mp3Path) {
		return false
	}
	archiveDir := ""
	if l != nil {
		archiveDir = l.archive.Dir
	}
	if isEpisodeArchivedOnDisk(podDir, mp3Path, archivedEpisodeSet(podDir), archiveDir) {
		return false
	}
	return !episode.IsAllAds(mp3Path) && !episode.IsEpisodeClean(mp3Path)
}

// PendingUncleanedItems returns uncleaned, non-archived episodes on disk in p
// that are not already in p's ad-removal queue, without modifying the queue.
func (l *Library) PendingUncleanedItems(p PodcastDirEntry) ([]QueueItem, error) {
	entries, err := episode.ReadQueue(p.Dir)
	if err != nil {
		return nil, err
	}
	archiveDir := ""
	if l != nil {
		archiveDir = l.archive.Dir
	}
	byName, byPath := queuedAudioIndex(p.Dir, entries)
	var pending []QueueItem
	for _, mp3 := range uncleanedPodcastAudioPaths(p.Dir, archiveDir) {
		fn := QueueFilename(p.Dir, mp3)
		if byName[strings.ToLower(fn)] || byPath[filepath.Clean(mp3)] {
			continue
		}
		title := EpisodeTitleFromPath(mp3)
		if title == "" {
			title = util.StripExt(fn)
		}
		pending = append(pending, QueueItem{
			PodcastID:  p.ShortID,
			EpisodeID:  EpisodeShortIDReadOnly(p.Dir, p.ShortID, mp3),
			Title:      title,
			AudioPath:  mp3,
			PodcastDir: p.Dir,
			Filename:   fn,
		})
	}
	return pending, nil
}

func enqueuePodcastWithArchive(podDir, archiveDir string) (int, error) {
	paths := uncleanedPodcastAudioPaths(podDir, archiveDir)
	if len(paths) == 0 {
		return 0, nil
	}

	added := 0
	err := episode.UpdateQueue(podDir, func(entries []string) []string {
		byName, byPath := queuedAudioIndex(podDir, entries)
		for _, mp3 := range paths {
			fn := QueueFilename(podDir, mp3)
			key := strings.ToLower(fn)
			cleanPath := filepath.Clean(mp3)
			if byName[key] || byPath[cleanPath] {
				continue
			}
			entries = append(entries, fn)
			byName[key] = true
			byPath[cleanPath] = true
			added++
		}
		return entries
	})
	if err != nil {
		return 0, err
	}
	return added, nil
}

func uncleanedPodcastAudioPaths(podDir, archiveDir string) []string {
	if isUnderArchiveDir(podDir, archiveDir) {
		return nil
	}
	archivedRel := archivedEpisodeSet(podDir)
	var paths []string
	for _, mp3 := range util.FindMP3Files(podDir) {
		if !episode.IsQueueAudioPath(mp3) {
			continue
		}
		if isEpisodeArchivedOnDisk(podDir, mp3, archivedRel, archiveDir) {
			continue
		}
		if episode.IsAllAds(mp3) || episode.IsEpisodeClean(mp3) {
			continue
		}
		paths = append(paths, mp3)
	}
	sort.Strings(paths)
	return paths
}

func queuedAudioIndex(podDir string, entries []string) (map[string]bool, map[string]bool) {
	byName := make(map[string]bool, len(entries))
	byPath := make(map[string]bool, len(entries))
	for _, e := range entries {
		byName[strings.ToLower(e)] = true
		if resolved, err := episode.ResolveQueueAudioPath(podDir, e); err == nil {
			byPath[filepath.Clean(resolved)] = true
		}
	}
	return byName, byPath
}

func archivedEpisodeSet(podDir string) map[string]bool {
	m, err := LoadArchiveManifest(podDir)
	if err != nil || m == nil || len(m.Episodes) == 0 {
		return nil
	}
	set := make(map[string]bool, len(m.Episodes))
	for _, ep := range m.Episodes {
		if ep.Filename == "" {
			continue
		}
		set[strings.ToLower(filepath.ToSlash(filepath.Clean(ep.Filename)))] = true
	}
	return set
}

func isEpisodeArchivedOnDisk(podDir, mp3Path string, archivedRel map[string]bool, archiveDir string) bool {
	if isUnderArchiveDir(mp3Path, archiveDir) || episode.IsArchived(mp3Path) {
		return true
	}
	if len(archivedRel) == 0 {
		return false
	}
	rel := strings.ToLower(filepath.ToSlash(filepath.Clean(QueueFilename(podDir, mp3Path))))
	return archivedRel[rel]
}

func isUnderArchiveDir(path, archiveDir string) bool {
	if strings.TrimSpace(archiveDir) == "" {
		return false
	}
	rel, err := filepath.Rel(canonicalDirPath(archiveDir), canonicalDirPath(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func canonicalDirPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// ClearPodcastQueue empties one podcast's ad-removal queue, also clearing the
// stored priority of everything that was in it.
func ClearPodcastQueue(podDir string) error {
	entries, err := episode.ReadQueue(podDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path, err := episode.ResolveQueueAudioPath(podDir, entry)
		if err != nil {
			continue
		}
		if err := episode.ClearQueuePriority(path); err != nil {
			return err
		}
	}
	return episode.UpdateQueue(podDir, func([]string) []string { return []string{} })
}

// ClearAllQueues empties every podcast queue in the library and returns how
// many podcasts had a queue file. The count is of queue files present, not of
// non-empty queues: a podcast whose queue is already empty still counts, which
// is what the reported total has always meant.
func (l *Library) ClearAllQueues() (int, error) {
	cleared := 0
	for _, p := range l.QueuePodcasts() {
		if _, err := os.Stat(filepath.Join(p.Dir, episode.QueueFileName)); err != nil {
			continue
		}
		if err := ClearPodcastQueue(p.Dir); err != nil {
			return cleared, err
		}
		cleared++
	}
	return cleared, nil
}
