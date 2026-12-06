package cli

import (
	"fmt"
	"path/filepath"

	"github.com/sarielhp/clihelp"

	"pod/pkg/episode"
	"pod/pkg/podcast"
	"pod/pkg/util"
)

func buildQueueRescanSubcommand(opts *CLIOptions, action *string) clihelp.Command {
	return clihelp.Command{
		Name:        "rescan",
		Description: "Scan disk for uncleaned, non-archived episodes, enqueue them, and remove ads",
		UsageLine:   "pod queue rescan [podcast-id] [options]",
		Args:        clihelp.MaximumNArgs(1),
		Options: []clihelp.Option{
			clihelp.Bool(&opts.Quiet, "-q, --quiet", false, "Quiet mode"),
			clihelp.Bool(&opts.Verbose, "-v, --verbose", false, "Verbose output"),
			clihelp.Bool(&opts.DryRun, "--dry-run", false, "Simulate rescan and processing without making changes"),
			clihelp.String(&opts.Force, "-f, --force <type>", "", "Force re-processing (all, whisper, llm)"),
			clihelp.String(&opts.UseLLM, "--use-llm <name|id>", "", "Select specific LLM profile"),
		},
		Examples: []clihelp.Example{
			{
				Line:        "pod queue rescan",
				Description: "Scan disk for uncleaned non-archived episodes, queue them, and remove ads",
			},
			{
				Line:        "pod queue rescan --dry-run",
				Description: "Preview which uncleaned episodes would be queued and processed",
			},
			{
				Line:        "pod queue rescan <podcast-id>",
				Description: "Rescan and process ad removal for a specific podcast",
			},
		},
		Run: func(ctx *clihelp.Context) error {
			*action = "queue"
			opts.QueueSubcmd = "rescan"
			opts.Args = ctx.Args
			return nil
		},
	}
}

func handleQueueRescan(lib *podcast.Library, cfg Config, cli CLIOptions, target string) error {
	if cli.DryRun {
		items, err := collectRescanDryRunItems(lib, cli, target)
		if err != nil {
			return err
		}
		return finishQueueRun(items, cfg, cli)
	}
	proceed, err := rescanAndEnqueueQueue(lib, cli, target)
	if err != nil {
		return err
	}
	if !proceed {
		return nil
	}
	items, err := lib.QueueItems(target)
	if err != nil {
		return err
	}
	return finishQueueRun(items, cfg, cli)
}

func rescanQueueTargets(lib *podcast.Library, target string) ([]podcast.PodcastDirEntry, *ResolvedEpisode, error) {
	if target == "" {
		return lib.QueuePodcasts(), nil, nil
	}
	res, err := lib.ResolveQueueTarget(target)
	if err != nil {
		return nil, nil, err
	}
	if res.IsPodcast() {
		return []podcast.PodcastDirEntry{{
			Dir:        res.Podcast.Dir,
			FolderName: res.Podcast.FolderName,
			Title:      res.Podcast.Title,
			ShortID:    res.Podcast.ShortID,
		}}, nil, nil
	}
	if res.IsEpisode() {
		return nil, res.Episode, nil
	}
	return nil, nil, fmt.Errorf("unrecognized target %q", target)
}

func rescanAndEnqueueQueue(lib *podcast.Library, cli CLIOptions, target string) (bool, error) {
	podcasts, ep, err := rescanQueueTargets(lib, target)
	if err != nil {
		return false, err
	}
	if ep != nil {
		return rescanSingleEpisode(lib, cli, target, ep)
	}

	totalAdded := 0
	for _, p := range podcasts {
		count, err := lib.EnqueueUncleanedPodcast(p.Dir)
		if err != nil {
			return false, err
		}
		if count > 0 {
			fmt.Fprintf(progressFor(cli), "Added %d uncleaned episode(s) of %s [%s] to queue\n",
				count, util.Bold(util.DisplayName(p.Title)), util.BoldCyan(p.ShortID))
			totalAdded += count
		}
	}
	fmt.Fprintf(progressFor(cli), "Rescan added %d uncleaned episode(s) across %d podcast(s) to queue.\n",
		totalAdded, len(podcasts))
	return true, nil
}

func rescanSingleEpisode(lib *podcast.Library, cli CLIOptions, target string, ep *ResolvedEpisode) (bool, error) {
	if lib.IsEpisodeUncleanedOnDisk(ep.PodcastDir, ep.Path) {
		added, err := episode.AddToQueueChecked(ep.PodcastDir, podcast.QueueFilename(ep.PodcastDir, ep.Path))
		if err != nil {
			return false, err
		}
		if added {
			fmt.Fprintf(progressFor(cli), "Added to queue: [%s] %s\n",
				util.BoldCyan(ep.ShortID), util.DisplayName(ep.Title))
		}
		return true, nil
	}
	if items, err := lib.QueueItems(target); err == nil && len(items) > 0 {
		return true, nil
	}
	fmt.Fprintf(progressFor(cli), "Episode [%s] %s does not need ad removal.\n",
		util.BoldCyan(ep.ShortID), util.DisplayName(ep.Title))
	return false, nil
}

func collectRescanDryRunItems(lib *podcast.Library, cli CLIOptions, target string) ([]queueEpisodeItem, error) {
	podcasts, ep, err := rescanQueueTargets(lib, target)
	if err != nil {
		return nil, err
	}
	if ep != nil {
		return collectRescanDryRunEpisode(lib, cli, ep)
	}

	var combined []queueEpisodeItem
	for _, p := range podcasts {
		queued, err := podcast.PodcastQueue(p)
		if err != nil {
			return nil, err
		}
		pending, err := lib.PendingUncleanedItems(p)
		if err != nil {
			return nil, err
		}
		for _, it := range pending {
			fmt.Fprintf(outFor(cli), "[dry-run] Would queue for AdR: [%s] %s (%s)\n",
				it.EpisodeID, util.DisplayName(it.Title), it.Filename)
		}
		combined = append(combined, queued...)
		combined = append(combined, pending...)
	}
	return combined, nil
}

func collectRescanDryRunEpisode(lib *podcast.Library, cli CLIOptions, ep *ResolvedEpisode) ([]queueEpisodeItem, error) {
	podEntry := podcast.PodcastDirEntry{
		Dir:        ep.PodcastDir,
		FolderName: filepath.Base(ep.PodcastDir),
		Title:      ep.PodcastTitle,
		ShortID:    ep.PodcastShortID,
	}
	queued, err := podcast.PodcastQueue(podEntry)
	if err != nil {
		return nil, err
	}
	cleanTarget := filepath.Clean(ep.Path)
	for _, it := range queued {
		if filepath.Clean(it.AudioPath) == cleanTarget {
			return []queueEpisodeItem{it}, nil
		}
	}
	if !lib.IsEpisodeUncleanedOnDisk(ep.PodcastDir, ep.Path) {
		return nil, nil
	}
	item := queueEpisodeItem{
		PodcastID:  ep.PodcastShortID,
		EpisodeID:  ep.ShortID,
		Title:      ep.Title,
		AudioPath:  ep.Path,
		PodcastDir: ep.PodcastDir,
		Filename:   podcast.QueueFilename(ep.PodcastDir, ep.Path),
	}
	fmt.Fprintf(outFor(cli), "[dry-run] Would queue for AdR: [%s] %s (%s)\n",
		item.EpisodeID, util.DisplayName(item.Title), item.Filename)
	return []queueEpisodeItem{item}, nil
}
