package adremoval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"pod/pkg/audio"
	"pod/pkg/config"
	"pod/pkg/detect"
	"pod/pkg/episode"
	"pod/pkg/format"
	"pod/pkg/gemini"
	"pod/pkg/pipeline"
	"pod/pkg/progress"
	"pod/pkg/transcribe"
	"pod/pkg/types"
	"pod/pkg/util"
)

// markTranscriptionStarted records that this episode is being transcribed,
// along with what the source audio was before anything was cut from it.
func markTranscriptionStarted(mainMP3File, sourceAudioFile string, totalDuration float64, verbose bool) {
	err := episode.UpdateEpisodeStatus(mainMP3File, func(st *types.EpisodeStatusFile) {
		st.Status = types.StateTranscribingLocally
		st.Original.DurationSec = totalDuration
		if fi, err := os.Stat(sourceAudioFile); err == nil {
			st.Original.SizeBytes = fi.Size()
		}
	})
	if err != nil && verbose {
		fmt.Fprintf(os.Stderr, "Warning: failed to update episode status: %v\n", err)
	}
}

// applyPreviewLimit truncates the audio when only the first few minutes were
// asked for, returning the duration actually being transcribed.
func applyPreviewLimit(sourceAudioFile *string, totalDuration float64, opts types.ProcOptions) float64 {
	if opts.TranscribeMin == "" {
		return totalDuration
	}
	limited, err := pipeline.HandleTranscribeMin(sourceAudioFile, totalDuration, opts.TranscribeMin)
	if err != nil && !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Warning: failed to truncate preview audio: %v\n", err)
	}
	return limited
}

// discardTruncatedPreview removes the temporary audio a preview limit made.
func discardTruncatedPreview(sourceAudioFile string) {
	if strings.HasSuffix(sourceAudioFile, ".truncated.wav") {
		os.Remove(sourceAudioFile)
	}
}

// episodeJob is one episode's resolved paths and settings, handed to each
// processing stage as a unit instead of as ten positional arguments.
type episodeJob struct {
	sourceAudioFile string
	jsonFile        string
	mainMP3File     string
	precutFile      string
	outputFile      string
	totalDuration   float64
	cfg             types.Config
	opts            types.ProcOptions
	selectedProfile types.LLMProfile
	fileStartTime   time.Time
	rep             progress.Reporter
}

func processSingleAudioFile(idx, totalFiles, processedCount int, inputFile string, opts types.ProcOptions, config types.Config, batchStartTime time.Time, selectedProfile types.LLMProfile, rep progress.Reporter) (Report, error) {
	fileStartTime := time.Now()

	if strings.HasSuffix(inputFile, ".json") {
		pipeline.ProcessJSONFile(inputFile, opts)
		return Report{}, nil
	}

	mainMP3File, precutFile, sourceAudioFile := episode.ResolveAudioFiles(inputFile, opts.Verbose)
	baseName := util.StripExt(mainMP3File)
	jsonFile := opts.TranscriptPath
	if jsonFile == "" {
		jsonFile = baseName + ".transcript.json"
	}
	outputFile := episode.ResolveOutputFile(mainMP3File, opts.Output, totalFiles)

	fileLock, ok, shouldStop := checkSkipOrLockAudioFile(mainMP3File, inputFile, idx, totalFiles, processedCount, opts)
	if shouldStop {
		return Report{}, errLimitReached
	}
	if !ok {
		return Report{}, errSkipped
	}
	defer fileLock.Release()

	artifacts, stages := planForEpisode(mainMP3File, opts)

	totalDuration := audio.GetAudioDuration(sourceAudioFile)
	if err := verifyMusicSource(mainMP3File, precutFile, totalDuration, config.YamnetURL); err != nil {
		return Report{Processed: true}, err
	}
	markTranscriptionStarted(mainMP3File, sourceAudioFile, totalDuration, opts.Verbose)
	totalDuration = applyPreviewLimit(&sourceAudioFile, totalDuration, opts)
	job := episodeJob{
		sourceAudioFile: sourceAudioFile, jsonFile: jsonFile, mainMP3File: mainMP3File,
		precutFile: precutFile, outputFile: outputFile, totalDuration: totalDuration,
		cfg: config, opts: opts, selectedProfile: selectedProfile, fileStartTime: fileStartTime, rep: rep,
	}
	if opts.Recut && artifacts.HasCuts {
		err := recutReviewedEpisode(job)
		return Report{Processed: true}, err
	}

	if config.YamnetURL == "" && hasStage(stages, pipeline.StageTranscribe) {
		var success, handled bool
		switch {
		case canRunSpeculativeRace(config, opts):
			success, handled = handleSpeculativeStep(job)
		case isGeminiEngine(config, opts):
			success, handled = handleGeminiStepWithFallback(job)
		}
		if handled {
			discardTruncatedPreview(sourceAudioFile)
			if !success {
				return Report{Processed: true}, fmt.Errorf("ad removal failed for %s", inputFile)
			}
			return Report{Processed: true}, nil
		}
	}

	transData, t0Step1, ok, hasErr := runLocalTranscriptionStep(sourceAudioFile, jsonFile, mainMP3File, totalDuration, config, opts, selectedProfile, fileStartTime, rep)
	if hasErr {
		return Report{Processed: true}, fmt.Errorf("transcription failed for %s", inputFile)
	}
	if !ok {
		return Report{Processed: true}, nil
	}
	if transData != nil && transData.GapReview != nil && transData.GapReview.Duration > totalDuration {
		totalDuration = transData.GapReview.Duration
	}

	cutSuccess := runLocalAdDetectionAndCutStep(transData, sourceAudioFile, mainMP3File, precutFile, outputFile, totalDuration, config, opts, selectedProfile, fileStartTime, t0Step1, rep)
	if strings.HasSuffix(sourceAudioFile, ".truncated.wav") {
		os.Remove(sourceAudioFile)
	}
	if !cutSuccess {
		return Report{Processed: true}, fmt.Errorf("ad detection or cut failed for %s", inputFile)
	}
	return Report{Processed: true}, nil
}

func canRunSpeculativeRace(cfg types.Config, opts types.ProcOptions) bool {
	if !cfg.IsSpeculativeTranscriptionEnabled() || opts.WhisperEngine != "" {
		return false
	}
	racers := pipeline.ResolveSpeculativeRacers(cfg, opts, cfg.WhisperLanguage)
	if len(racers) < 2 {
		if isOpen, until, reason := gemini.IsCircuitBreakerOpen(); isOpen && !opts.Quiet {
			for _, s := range cfg.GetCompetingServices() {
				if strings.EqualFold(s, "gemini") || strings.EqualFold(s, "google") {
					fmt.Printf("   %s\n", util.BoldYellow(fmt.Sprintf("Gemini in cooldown until %s (%s); skipping speculative race and using direct transcription.", until.Format("15:04:05"), reason)))
					break
				}
			}
		}
		return false
	}
	return true
}

func handleSpeculativeStep(job episodeJob) (bool, bool) {
	t0Step1 := time.Now()
	speedFactor := job.cfg.WhisperSpeedFactor
	if speedFactor <= 0 {
		speedFactor = 7.0
	}
	id3Tags := audio.ExtractID3Tags(job.sourceAudioFile)
	isHebrew := transcribe.IsHebrewAudio(job.sourceAudioFile, id3Tags, job.cfg.WhisperLanguage)
	whisperPrompt := job.cfg.WhisperPrompt
	if whisperPrompt == "" {
		whisperPrompt = pipeline.ExtractMetadataPrompt(job.sourceAudioFile, id3Tags, job.selectedProfile, job.opts)
	}
	dockerContainer := job.cfg.WhisperDockerContainer
	if dockerContainer == "" {
		dockerContainer = transcribe.DetectWhisperDockerContainer(job.cfg.WhisperURL)
	}

	td, ads, geminiWon, err := pipeline.RunSpeculativeParallelRace(context.Background(), job.sourceAudioFile, job.cfg, job.opts, job.totalDuration, speedFactor, whisperPrompt, job.cfg.WhisperLanguage, dockerContainer, isHebrew, job.rep)
	if err != nil {
		util.Errorf("Speculative transcription error: %v", err)
		return false, false
	}

	if job.opts.SaveTranscript {
		pipeline.SaveJSONTranscript(job.mainMP3File, td, job.jsonFile, job.opts.Quiet, id3Tags)
	}

	if handleExportOrPreviewReturns(td, job.totalDuration, job.fileStartTime, job.sourceAudioFile, job.jsonFile, job.opts) {
		return true, true
	}

	if geminiWon {
		return finalizeGeminiEpisode(job, td, ads, t0Step1), true
	}

	detectAndSanitizeTranscriptLanguage(td, job.cfg.WhisperLanguage, true, job.opts.Quiet)
	if !validateTranscriptSanity(td, job.totalDuration, job.opts.Quiet) {
		return false, true
	}

	cutSuccess := runLocalAdDetectionAndCutStep(td, job.sourceAudioFile, job.mainMP3File, job.precutFile, job.outputFile, job.totalDuration, job.cfg, job.opts, job.selectedProfile, job.fileStartTime, t0Step1, job.rep)
	return cutSuccess, true
}

func finalizeGeminiEpisode(job episodeJob, td *types.TranscriptionData, ads []types.AdSegment, t0Step1 time.Time) bool {
	boilerplate := pipeline.BoilerplateCuts(filepath.Dir(job.mainMP3File), td)
	if len(boilerplate) > 0 && !job.opts.Quiet {
		fmt.Printf("Boilerplate: %d recurring passage(s) added to Gemini cuts.\n", len(boilerplate))
	}
	ads = append(ads, boilerplate...)
	if len(ads) > 0 {
		ads = format.MergeIntervals(ads)
	}
	t0Step2 := time.Now()
	if err := updateTranscriptAdDetectionStatus(job.jsonFile, true, "completed", "gemini-flash", "", len(ads)); err != nil && job.opts.Verbose {
		fmt.Fprintf(os.Stderr, "Warning: failed to update transcript ad status: %v\n", err)
	}
	if err := updateStatusAdDetection(job.mainMP3File, true, "completed", "gemini-flash", ""); err != nil && job.opts.Verbose {
		fmt.Fprintf(os.Stderr, "Warning: failed to update episode status: %v\n", err)
	}
	if len(ads) == 0 {
		handleNoAdsDetected(job.mainMP3File, job.sourceAudioFile, job.outputFile, job.totalDuration, job.selectedProfile, job.opts, job.fileStartTime, t0Step1, t0Step2)
		return true
	}
	cutsResult := format.SaveDetectedCutsJSON(job.mainMP3File, job.totalDuration, ads, &job.selectedProfile, job.opts.Quiet, job.opts.ForceLLM)
	if cutsResult.Err != nil {
		return false
	}
	t0Step3 := time.Now()
	return executeLocalAudioCutting(job.sourceAudioFile, job.mainMP3File, job.precutFile, job.outputFile, cutsResult.KeepSegments, ads, job.totalDuration, job.cfg, job.opts, job.selectedProfile, job.fileStartTime, t0Step1, t0Step2, t0Step3)
}

func handleGeminiStepWithFallback(job episodeJob) (bool, bool) {
	if runGeminiPipelineStep(job) {
		return true, true
	}
	if !job.opts.Quiet {
		fmt.Println()
		fmt.Println("\n" + util.BoldYellow("Transcription: Gemini processing failed. Falling back to Whisper...") + "\n")
	}
	fallbackCfg := config.PrepareWhisperFallbackConfig(job.cfg)
	fallbackOpts := job.opts
	fallbackOpts.WhisperEngine = string(fallbackCfg.WhisperEngine)
	transData, t0Step1, ok, hasErr := runLocalTranscriptionStep(job.sourceAudioFile, job.jsonFile, job.mainMP3File, job.totalDuration, fallbackCfg, fallbackOpts, job.selectedProfile, job.fileStartTime, job.rep)
	if hasErr || !ok {
		return false, true
	}
	if transData != nil && transData.GapReview != nil && transData.GapReview.Duration > job.totalDuration {
		job.totalDuration = transData.GapReview.Duration
	}
	cutSuccess := runLocalAdDetectionAndCutStep(transData, job.sourceAudioFile, job.mainMP3File, job.precutFile, job.outputFile, job.totalDuration, fallbackCfg, fallbackOpts, job.selectedProfile, job.fileStartTime, t0Step1, job.rep)
	return cutSuccess, true
}

func runLocalTranscriptionStep(sourceAudioFile, jsonFile, mainMP3File string, totalDuration float64, cfg types.Config, opts types.ProcOptions, selectedProfile types.LLMProfile, fileStartTime time.Time, rep progress.Reporter) (*types.TranscriptionData, time.Time, bool, bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var musicReview *pipeline.MusicReview
	if cfg.YamnetURL != "" {
		cfg, opts = whisperFirstSettings(cfg, opts)
		musicReview = pipeline.StartMusicReview(ctx, pipeline.MusicReviewRequest{AudioPath: sourceAudioFile, CachePath: pipeline.MusicCachePath(mainMP3File), Duration: totalDuration, Config: cfg, Options: opts, Reporter: rep})
		wp := config.GetActiveWhisperProfile(&cfg)
		if wp.Engine != types.WhisperEngineLocal {
			transcribe.WakeServer(cfg.WhisperURL, cfg.WhisperWakeCommand, opts.Quiet)
		}
	}
	speedFactor := cfg.WhisperSpeedFactor
	if speedFactor <= 0 {
		speedFactor = 7.0
	}
	t0Step1 := time.Now()
	isNewlyTranscribed := false
	id3Tags := map[string]string{}

	transcriptionData, err := pipeline.LoadOrTranscribe(sourceAudioFile, jsonFile, cfg, opts, selectedProfile, totalDuration, speedFactor, cfg.WhisperLanguage, cfg.WhisperPrompt, id3Tags, &isNewlyTranscribed, &t0Step1, rep)
	if err != nil {
		util.Errorf("Error: %v", err)
		return nil, t0Step1, false, true
	}
	if musicReview != nil {
		reviewErr := musicReview.Review(ctx, transcriptionData)
		if err := saveReviewedTranscript(jsonFile, transcriptionData, id3Tags); err != nil {
			util.Errorf("Save reviewed transcript: %v", err)
			return nil, t0Step1, false, true
		}
		if reviewErr != nil {
			recordGapReviewFailure(mainMP3File, reviewErr)
			util.Errorf("Gap review: %v", reviewErr)
			return nil, t0Step1, false, true
		}
		// If YAMNet's decoded PCM duration revealed that ffprobe's container
		// bitrate estimate undercounted the audio length, use the decoded duration
		// so audio cutting does not truncate the end of the episode.
		if transcriptionData != nil && transcriptionData.GapReview != nil && transcriptionData.GapReview.Duration > totalDuration {
			totalDuration = transcriptionData.GapReview.Duration
		}
	}

	detectAndSanitizeTranscriptLanguage(transcriptionData, cfg.WhisperLanguage, isNewlyTranscribed, opts.Quiet)
	if !validateTranscriptSanity(transcriptionData, totalDuration, opts.Quiet) {
		return nil, t0Step1, false, true
	}

	if isNewlyTranscribed && opts.SaveTranscript {
		pipeline.SaveJSONTranscript(mainMP3File, transcriptionData, jsonFile, opts.Quiet, id3Tags)
	}

	if handleExportOrPreviewReturns(transcriptionData, totalDuration, fileStartTime, sourceAudioFile, jsonFile, opts) {
		return nil, t0Step1, false, false
	}
	return transcriptionData, t0Step1, true, false
}

func runLocalAdDetectionAndCutStep(transcriptionData *types.TranscriptionData, sourceAudioFile, mainMP3File, precutFile, outputFile string, totalDuration float64, cfg types.Config, opts types.ProcOptions, selectedProfile types.LLMProfile, fileStartTime, t0Step1 time.Time, rep progress.Reporter) bool {
	boilerplate := pipeline.BoilerplateCuts(filepath.Dir(mainMP3File), transcriptionData)
	if len(boilerplate) > 0 && !opts.Quiet {
		fmt.Printf("Boilerplate: %d recurring passage(s) cut before ad detection.\n", len(boilerplate))
	}
	formattedTranscript := pipeline.FormatTranscript(pipeline.WithoutSpans(transcriptionData, boilerplate), totalDuration)
	t0Step2 := time.Now()
	if !opts.Quiet {
		fmt.Println()
		fmt.Println(util.BoldYellow("Step 2/3: Detecting ad/sponsor segments..."))
	}
	jsonFile := opts.TranscriptPath
	if jsonFile == "" {
		jsonFile = util.StripExt(mainMP3File) + ".transcript.json"
	}
	detect.AnnounceAdDetection(selectedProfile, rep)
	detector := detect.NewLLMAdDetector(selectedProfile, selectedProfile.APIKey, detect.DefaultLLMTimeout)
	adSegments, err := detector.DetectAds(context.Background(), formattedTranscript)
	if err != nil {
		if !opts.Quiet {
			util.Errorf("Error during LLM ad detection: %v", err)
		}
		if err := updateTranscriptAdDetectionStatus(jsonFile, false, "failed", selectedProfile.Model, err.Error(), 0); err != nil && opts.Verbose {
			fmt.Fprintf(os.Stderr, "Warning: failed to update transcript ad status: %v\n", err)
		}
		if err := updateStatusAdDetection(mainMP3File, false, "failed", selectedProfile.Model, err.Error()); err != nil && opts.Verbose {
			fmt.Fprintf(os.Stderr, "Warning: failed to update episode status: %v\n", err)
		}
		if err := episode.UpdateEpisodeStatus(mainMP3File, func(st *types.EpisodeStatusFile) {
			st.Status = types.StateFailed
		}); err != nil && opts.Verbose {
			fmt.Fprintf(os.Stderr, "Warning: failed to update episode status: %v\n", err)
		}
		return false
	}
	if err := updateTranscriptAdDetectionStatus(jsonFile, true, "completed", selectedProfile.Model, "", len(adSegments)); err != nil && opts.Verbose {
		fmt.Fprintf(os.Stderr, "Warning: failed to update transcript ad status: %v\n", err)
	}
	if err := updateStatusAdDetection(mainMP3File, true, "completed", selectedProfile.Model, ""); err != nil && opts.Verbose {
		fmt.Fprintf(os.Stderr, "Warning: failed to update episode status: %v\n", err)
	}
	adSegments = append(adSegments, boilerplate...)
	adSegments = append(adSegments, reviewedMusicCuts(cfg, transcriptionData)...)
	if len(adSegments) > 0 {
		adSegments = format.MergeIntervals(adSegments)
	}
	preserved := preservedTranscriptGaps(transcriptionData)
	adSegments = format.PreserveGaps(adSegments, preserved)
	if len(adSegments) == 0 {
		handleNoAdsDetected(mainMP3File, sourceAudioFile, outputFile, totalDuration, selectedProfile, opts, fileStartTime, t0Step1, t0Step2, preserved...)
		return true
	}

	cutsResult := format.SaveDetectedCutsJSON(mainMP3File, totalDuration, adSegments, &selectedProfile, opts.Quiet, opts.ForceLLM, preserved...)
	if cutsResult.Err != nil {
		return false
	}
	if isAllAdEpisode(totalDuration, cutsResult.KeepSegments, boilerplate) {
		return markAllAds(mainMP3File, adSegments, opts.Quiet)
	}
	t0Step3 := time.Now()
	return executeLocalAudioCutting(sourceAudioFile, mainMP3File, precutFile, outputFile, cutsResult.KeepSegments, adSegments, totalDuration, cfg, opts, selectedProfile, fileStartTime, t0Step1, t0Step2, t0Step3)
}

func planForEpisode(mainMP3File string, opts types.ProcOptions) (pipeline.Artifacts, []pipeline.Stage) {
	baseName := util.StripExt(mainMP3File)
	jsonFile := opts.TranscriptPath
	if jsonFile == "" {
		jsonFile = baseName + ".transcript.json"
	}
	cutsFile := baseName + ".cuts.json"
	artifacts := pipeline.Artifacts{
		HasTranscript: util.FileExists(jsonFile),
		HasCuts:       util.FileExists(cutsFile),
		IsClean:       episode.IsEpisodeClean(mainMP3File),
	}
	force := pipeline.ForceOptions{
		Force:           opts.Force != "",
		ForceTranscribe: opts.ForceTranscribe,
		ForceDetect:     opts.ForceLLM,
		Recut:           opts.Recut,
	}
	var stFile types.EpisodeStatusFile
	if st, _ := episode.LoadEpisodeStatus(episode.StatusPathFor(mainMP3File)); st != nil {
		stFile = *st
	}
	return artifacts, pipeline.Plan(stFile, artifacts, force)
}

func hasStage(stages []pipeline.Stage, target pipeline.Stage) bool {
	for _, s := range stages {
		if s == target {
			return true
		}
	}
	return false
}

func checkSkipOrLockAudioFile(mainMP3File, inputFile string, idx, totalFiles, processedCount int, opts types.ProcOptions) (*util.FileLockWrapper, bool, bool) {
	shortName := util.DisplayName(filepath.Base(inputFile))
	_, stages := planForEpisode(mainMP3File, opts)
	if len(stages) == 0 {
		if opts.Verbose && !opts.Quiet {
			fmt.Printf("skipping: %s\n", shortName)
		}
		return nil, false, false
	}
	if opts.Count > 0 && processedCount >= opts.Count {
		if !opts.Quiet {
			fmt.Printf("\nReached maximum episode processing limit (%d). Done.\n", opts.Count)
		}
		return nil, false, true
	}

	fileLock, err := util.AcquireFileLock(mainMP3File)
	if err != nil {
		if !opts.Quiet {
			util.Errorf("Cannot safely process %s: %v", shortName, err)
		}
		return nil, false, false
	}
	if fileLock == nil {
		if !opts.Quiet {
			fmt.Printf("⏭️  Skipping '%s' (currently being processed by another instance)\n", shortName)
		}
		return nil, false, false
	}

	if !opts.Quiet {
		printEpisodeHeader(inputFile, idx, totalFiles, processedCount, opts)
	}
	return fileLock, true, false
}

// printEpisodeHeader leads with the podcast and the episode, each on its own
// line, so the two names are readable before any processing detail.
func printEpisodeHeader(inputFile string, idx, totalFiles, processedCount int, opts types.ProcOptions) {
	fmt.Println()
	// Resolve first: a relative argument would otherwise name the podcast ".".
	resolved := inputFile
	if abs, err := filepath.Abs(inputFile); err == nil {
		resolved = abs
	}
	podcastDir := episode.DetectPodcastDirForAudio(resolved)
	podcastName := filepath.Base(podcastDir)
	episodeName := episode.EpisodeTitleFromPath(resolved)
	fmt.Printf("%s %s\n", util.BoldCyan("Podcast:"), util.Bold(util.DisplayName(podcastName)))
	fmt.Printf("%s %s\n", util.BoldCyan("Episode:"), util.Bold(util.DisplayName(episodeName)))
	switch {
	case opts.Count > 0:
		fmt.Printf("Processing (%d/%d limit): %s\n", processedCount, opts.Count, podcastDir)
	case totalFiles > 1:
		fmt.Printf("Processing (%d/%d): %s\n", idx+1, totalFiles, podcastDir)
	default:
		fmt.Printf("Processing: %s\n", podcastDir)
	}
}

func detectAndSanitizeTranscriptLanguage(transcriptionData *types.TranscriptionData, whisperLanguage string, isNewlyTranscribed, quiet bool) {
	detectedLang := transcriptionData.Language
	if detectedLang == "" && len(transcriptionData.Segments) > 0 {
		detectedLang = transcriptionData.Segments[0].Language
	}
	if !quiet && detectedLang != "" {
		langLabel := "(auto-detected)"
		if whisperLanguage != "" {
			langLabel = "(config override)"
		}
		fmt.Printf("   Detected language: %s %s\n", strings.ToUpper(detectedLang), langLabel)
	}

	if whisperLanguage == "" && isNewlyTranscribed {
		fullText := transcriptionData.Text
		if fullText == "" {
			for _, seg := range transcriptionData.Segments {
				fullText += seg.Text + " "
			}
		}
		scriptLang := detectScriptLanguage(fullText)
		if scriptLang != "" && scriptLang != detectedLang {
			transcriptionData.Language = scriptLang
			if !quiet {
				fmt.Printf("   Corrected language from %s to %s (detected from script)\n", strings.ToUpper(detectedLang), strings.ToUpper(scriptLang))
			}
		}
	}
}

func handleExportOrPreviewReturns(transcriptionData *types.TranscriptionData, totalDuration float64, fileStartTime time.Time, sourceAudioFile, jsonFile string, opts types.ProcOptions) bool {
	if opts.ExportSRT {
		if _, err := format.ConvertJSONToSRT(jsonFile, transcriptionData, opts.TranscriptPath, opts.Quiet); err != nil && !opts.Quiet {
			util.Errorf("Error exporting SRT: %v", err)
		}
	}
	if opts.ExportTXT {
		if _, err := format.ConvertJSONToTXT(jsonFile, transcriptionData, totalDuration, opts.TranscriptPath, opts.Quiet); err != nil && !opts.Quiet {
			util.Errorf("Error exporting TXT: %v", err)
		}
	}
	if opts.ExportSRT || opts.ExportTXT {
		if !opts.Quiet {
			fmt.Printf("Export completed in %s\n", format.FormatClock(time.Since(fileStartTime).Seconds()))
		}
		return true
	}
	if opts.TranscribeMin != "" {
		if !opts.Quiet {
			fmt.Printf("Preview transcription completed in %s\n   Transcript saved - original file was not modified.\n", format.FormatClock(time.Since(fileStartTime).Seconds()))
		}
		if strings.HasSuffix(sourceAudioFile, ".truncated.wav") {
			os.Remove(sourceAudioFile)
		}
		return true
	}
	return false
}

func installNoAdsOutput(source, output string) error {
	if source == output {
		return nil
	}
	workDir := util.WorkDirFor(output)
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return err
	}
	tmp := filepath.Join(workDir, filepath.Base(output)+".tmp"+filepath.Ext(output))
	if err := util.VerifyTempFile(tmp); err != nil {
		return err
	}

	if err := util.CopyFileErr(source, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := util.SafeMove(tmp, output); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.RemoveAll(workDir)
	return nil
}

// minAllAdBoilerplateFraction is how much of an episode recorded boilerplate
// must cover, on its own, before a cut that would leave almost nothing is taken
// as an all-promotional episode rather than a detector misreading timestamps.
const minAllAdBoilerplateFraction = 0.10

// isAllAdEpisode reports whether a cut too drastic to perform is corroborated
// by boilerplate: the LLM never sees the boilerplate passages, so when it marks
// everything else as promotion and the boilerplate is a substantial part of
// the episode, the two independent sources agree that nothing is left.
func isAllAdEpisode(totalDuration float64, keepSegments [][2]float64, boilerplate []types.AdSegment) bool {
	if !audio.KeepsTooLittle(totalDuration, keepSegments) || len(boilerplate) == 0 {
		return false
	}
	covered := 0.0
	for _, b := range format.MergeIntervals(append([]types.AdSegment(nil), boilerplate...)) {
		covered += b.End - b.Start
	}
	return covered >= totalDuration*minAllAdBoilerplateFraction
}

// markAllAds records that the whole episode is promotional. The audio is left
// untouched, the episode counts as processed so the queue drops it, and feeds
// omit it because there is nothing ad-free to serve.
func markAllAds(mainMP3File string, adSegments []types.AdSegment, quiet bool) bool {
	err := episode.UpdateEpisodeStatus(mainMP3File, func(st *types.EpisodeStatusFile) {
		st.Status = types.StateAllAds
		st.Cleaned = types.EpisodeAudioMeta{}
		st.Ads = make([]types.EpisodeAdCut, 0, len(adSegments))
		for _, ad := range adSegments {
			st.Ads = append(st.Ads, types.EpisodeAdCut(ad))
		}
	})
	if err != nil {
		util.Errorf("Error recording all-ad episode %s: %v", mainMP3File, err)
		return false
	}
	if !quiet {
		fmt.Println("The whole episode is promotional (ad cuts and recorded boilerplate agree).")
		fmt.Println("Marked all-ads: the audio is left as is and feeds omit the episode.")
	}
	return true
}

func handleNoAdsDetected(mainMP3File, sourceAudioFile, outputFile string, totalDuration float64, selectedProfile types.LLMProfile, opts types.ProcOptions, fileStartTime, t0Step1, t0Step2 time.Time, preserved ...types.KeepSegment) {
	if sourceAudioFile != outputFile {
		if err := installNoAdsOutput(sourceAudioFile, outputFile); err != nil {
			if !opts.Quiet {
				util.Errorf("Error installing output file: %v", err)
			}
			return
		}
	}
	if res := format.SaveDetectedCutsJSON(mainMP3File, totalDuration, nil, &selectedProfile, opts.Quiet, false, preserved...); res.Err != nil {
		return
	}
	if err := episode.UpdateEpisodeStatus(mainMP3File, func(st *types.EpisodeStatusFile) {
		st.Status = types.StateDone
		st.Cleaned = types.EpisodeAudioMeta{Filename: filepath.Base(outputFile), DurationSec: totalDuration}
		st.Ads = nil
	}); err != nil && !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Warning: failed to update episode status: %v\n", err)
	}
	if !opts.Quiet {
		fmt.Println("No ad segments detected by LLM!")
		printTimingSummary(opts.Verbose, totalDuration, totalDuration, 0, 0, 0, time.Since(t0Step1), time.Since(t0Step2), 0, time.Since(fileStartTime))
	}
	fmt.Printf("Result saved to: '%s'\n", outputFile)
}

func executeLocalAudioCutting(sourceAudioFile, mainMP3File, precutFile, outputFile string, keepSegments [][2]float64, adSegments []types.AdSegment, totalDuration float64, cfg types.Config, opts types.ProcOptions, selectedProfile types.LLMProfile, fileStartTime, t0Step1, t0Step2, t0Step3 time.Time) bool {
	if err := episode.UpdateEpisodeStatus(mainMP3File, func(st *types.EpisodeStatusFile) {
		st.Status = types.StateCuttingLocally
	}); err != nil && opts.Verbose {
		fmt.Fprintf(os.Stderr, "Warning: failed to update status to cutting: %v\n", err)
	}
	if !opts.Quiet {
		fmt.Println()
		fmt.Printf("Step 3/3: Cutting ads with ffmpeg (%d non-ad clips)...\n", len(keepSegments))
	}

	workDir := util.WorkDirFor(outputFile)
	if err := os.MkdirAll(workDir, 0755); err != nil {
		util.Errorf("Error creating work directory '%s': %v", workDir, err)
		return false
	}
	tempOutputFile := filepath.Join(workDir, filepath.Base(outputFile)+".tmp"+filepath.Ext(outputFile))
	if err := util.VerifyTempFile(tempOutputFile); err != nil {
		util.Errorf("Error: invalid temp output file '%s': %v", tempOutputFile, err)
		return false
	}

	if err := audio.DefaultProcessor.Cut(context.Background(), sourceAudioFile, keepSegments, tempOutputFile); err != nil {
		_ = os.Remove(tempOutputFile)
		_ = os.RemoveAll(workDir)
		util.Errorf("Failed to output ad-free audio for '%s': %v", mainMP3File, err)
		return false
	}

	if !installCutAudioAndPreserveOriginal(sourceAudioFile, mainMP3File, precutFile, outputFile, tempOutputFile, workDir, opts.Quiet) {
		return false
	}
	_ = os.RemoveAll(workDir)

	newDuration := audio.GetAudioDuration(outputFile)
	actualCut := totalDuration - newDuration
	pctCut := 0.0
	if totalDuration > 0 {
		pctCut = actualCut / totalDuration * 100
	}

	if err := updateEpisodeStatusAfterCut(mainMP3File, precutFile, outputFile, adSegments, newDuration, actualCut); err != nil && !opts.Quiet {
		fmt.Fprintf(os.Stderr, "Warning: failed to update episode status: %v\n", err)
	}

	if !opts.Quiet {
		printFullSummary(opts.Verbose, totalDuration, newDuration, actualCut, pctCut, len(adSegments), time.Since(t0Step1), time.Since(t0Step2), time.Since(t0Step3), time.Since(fileStartTime))
		fmt.Printf("\nSuccess! Ad-free episode saved to: '%s'\n", outputFile)
	}
	return true
}

func installCutAudioAndPreserveOriginal(sourceAudioFile, mainMP3File, precutFile, outputFile, tempOutputFile, workDir string, quiet bool) bool {
	preserved := false
	if sourceAudioFile == mainMP3File && util.FileExists(mainMP3File) {
		if err := checkPrecutSymlink(precutFile); err != nil {
			util.Errorf("Error: %v", err)
			return false
		}
		if err := os.Link(mainMP3File, precutFile); err != nil {
			if cpErr := util.CopyFileErr(mainMP3File, precutFile); cpErr != nil {
				util.Errorf("Error: could not preserve the original: %v", cpErr)
				return false
			}
		}
		preserved = true
		if !quiet {
			fmt.Printf("Original file preserved at: '%s'\n", precutFile)
		}
	}

	if mvErr := util.SafeMove(tempOutputFile, outputFile); mvErr != nil {
		if preserved {
			_ = os.Remove(precutFile)
		}
		util.Errorf("Error: could not install the cut audio: %v", mvErr)
		return false
	}
	return true
}

func updateEpisodeStatusAfterCut(mainMP3File, precutFile, outputFile string, adSegments []types.AdSegment, newDuration, actualCut float64) error {
	return episode.UpdateEpisodeStatus(mainMP3File, func(st *types.EpisodeStatusFile) {
		st.Status = types.StateDone
		if util.FileExists(precutFile) {
			st.Original.Filename = filepath.Base(precutFile)
			if fi, err := os.Stat(precutFile); err == nil {
				st.Original.SizeBytes = fi.Size()
			}
		}
		st.Cleaned.Filename = filepath.Base(outputFile)
		st.Cleaned.DurationSec = newDuration
		st.Cleaned.AdDurationSec = actualCut
		if fi, err := os.Stat(outputFile); err == nil {
			st.Cleaned.SizeBytes = fi.Size()
		}
		if h, err := episode.ContentHash(outputFile); err == nil {
			st.Cleaned.ContentHash = h
		}
		st.Ads = make([]types.EpisodeAdCut, 0, len(adSegments))
		for _, ad := range adSegments {
			st.Ads = append(st.Ads, types.EpisodeAdCut(ad))
		}
	})
}
