package youtube

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"beatbot/config"

	sentry "github.com/getsentry/sentry-go"
	log "github.com/sirupsen/logrus"

	"google.golang.org/api/option"
	ytapi "google.golang.org/api/youtube/v3"
)

// ErrAgeRestricted is returned by GetVideoStream when yt-dlp reports that a
// video requires age verification. The caller should handle this separately
// from generic yt-dlp errors (e.g. no Sentry capture, user-friendly message).
var ErrAgeRestricted = errors.New("age restricted")
var ErrStreamBusy = errors.New("stream extractor busy")

// Bound concurrent extractor processes across guilds, including retry and radio
// requests. Waiting callers retain their context so cancellation releases them.
var streamExtractionSlots = make(chan struct{}, 3)

type VideoResponse struct {
	Title       string        `json:"title"`
	VideoID     string        `json:"video_id"`
	Duration    time.Duration `json:"duration"`
	ChannelName string        `json:"channel_name"`
}

type YoutubeStream struct {
	StreamURL string
	Title     string
	VideoID   string
}

// PlaylistVideoInfo represents a video within a YouTube playlist
type PlaylistVideoInfo struct {
	VideoID     string
	Title       string
	ChannelName string
	Position    int
}

// PlaylistResult contains playlist metadata and videos
type PlaylistResult struct {
	ID          string
	Name        string
	Videos      []PlaylistVideoInfo
	TotalVideos int
}

// YouTubeURLResult contains parsed YouTube URL information
type YouTubeURLResult struct {
	VideoID    string
	PlaylistID string
}

func ParseYoutubeUrl(_url string) string {
	parsedURL, err := url.Parse(_url)
	if err != nil {
		return ""
	}

	if parsedURL.Host == "www.youtube.com" || parsedURL.Host == "youtube.com" {
		return parsedURL.Query().Get("v")
	}

	return ""
}

// ParseYouTubeURL parses a YouTube URL and returns video ID and playlist ID if present
// Handles:
// - youtube.com/watch?v=VIDEO_ID - single video
// - youtube.com/watch?v=VIDEO_ID&list=PLAYLIST_ID - video in playlist context
// - youtube.com/playlist?list=PLAYLIST_ID - playlist URL
func ParseYouTubeURL(_url string) YouTubeURLResult {
	parsedURL, err := url.Parse(_url)
	if err != nil {
		return YouTubeURLResult{}
	}

	if parsedURL.Host != "www.youtube.com" && parsedURL.Host != "youtube.com" {
		return YouTubeURLResult{}
	}

	query := parsedURL.Query()
	return YouTubeURLResult{
		VideoID:    query.Get("v"),
		PlaylistID: query.Get("list"),
	}
}

func GetVideoByID(ctx context.Context, videoID string) (VideoResponse, error) {
	api_key := config.Config.Youtube.APIKey

	service, err := ytapi.NewService(ctx, option.WithAPIKey(api_key))
	if err != nil {
		log.Errorf("error creating YouTube client: %v", err)
		return VideoResponse{}, fmt.Errorf("error creating YouTube client: %v", err)
	}

	call := service.Videos.List([]string{"snippet"}).Id(videoID)
	response, err := call.Do()
	if err != nil {
		log.Errorf("error querying YouTube: %v", err)
		return VideoResponse{}, fmt.Errorf("error querying YouTube: %v", err)
	}

	if len(response.Items) > 0 {
		log.Tracef("video found: %v", response.Items[0].Snippet.Title)
		return VideoResponse{
			Title:       response.Items[0].Snippet.Title,
			VideoID:     videoID,
			ChannelName: response.Items[0].Snippet.ChannelTitle,
		}, nil
	}

	return VideoResponse{}, fmt.Errorf("no video found")
}

// GetPlaylistVideos fetches videos from a YouTube playlist
func GetPlaylistVideos(ctx context.Context, playlistID string, limit int) (*PlaylistResult, error) {
	logger := log.WithFields(log.Fields{"module": "youtube", "function": "GetPlaylistVideos", "playlist_id": playlistID})

	// Start Sentry span
	span := sentry.StartSpan(ctx, "youtube.get_playlist_videos")
	span.Description = "Fetch YouTube playlist videos"
	span.SetTag("playlist_id", playlistID)
	span.SetTag("limit", strconv.Itoa(limit))
	defer span.Finish()

	apiKey := config.Config.Youtube.APIKey
	service, err := ytapi.NewService(ctx, option.WithAPIKey(apiKey))
	if err != nil {
		logger.Errorf("error creating YouTube client: %v", err)
		sentry.CaptureException(err)
		span.Status = sentry.SpanStatusInternalError
		return nil, fmt.Errorf("error creating YouTube client: %v", err)
	}

	// Fetch playlist metadata
	playlistCall := service.Playlists.List([]string{"snippet", "contentDetails"}).Id(playlistID)
	playlistResponse, err := playlistCall.Do()
	if err != nil {
		logger.Errorf("error fetching playlist: %v", err)
		sentry.CaptureException(err)
		span.Status = sentry.SpanStatusInternalError
		// Check for common error patterns
		errStr := err.Error()
		if strings.Contains(errStr, "404") || strings.Contains(errStr, "playlistNotFound") {
			return nil, fmt.Errorf("playlist not found")
		}
		if strings.Contains(errStr, "403") || strings.Contains(errStr, "playlistForbidden") {
			return nil, fmt.Errorf("playlist is private")
		}
		return nil, fmt.Errorf("error fetching playlist: %v", err)
	}

	if len(playlistResponse.Items) == 0 {
		span.Status = sentry.SpanStatusNotFound
		return nil, fmt.Errorf("playlist not found")
	}

	playlist := playlistResponse.Items[0]
	playlistName := html.UnescapeString(playlist.Snippet.Title)
	totalVideos := int(playlist.ContentDetails.ItemCount)

	logger.Debugf("Found playlist: %s with %d total videos", playlistName, totalVideos)

	// Fetch playlist items
	itemsCall := service.PlaylistItems.List([]string{"snippet"}).
		PlaylistId(playlistID).
		MaxResults(int64(limit))

	itemsResponse, err := itemsCall.Do()
	if err != nil {
		logger.Errorf("error fetching playlist items: %v", err)
		sentry.CaptureException(err)
		span.Status = sentry.SpanStatusInternalError
		return nil, fmt.Errorf("error fetching playlist items: %v", err)
	}

	videos := make([]PlaylistVideoInfo, 0, len(itemsResponse.Items))
	for i, item := range itemsResponse.Items {
		// Skip deleted or private videos (they have empty video IDs or specific titles)
		videoID := item.Snippet.ResourceId.VideoId
		if videoID == "" {
			logger.Debugf("Skipping item at position %d: no video ID (likely deleted/private)", i)
			continue
		}

		videos = append(videos, PlaylistVideoInfo{
			VideoID:     videoID,
			Title:       html.UnescapeString(item.Snippet.Title),
			ChannelName: html.UnescapeString(item.Snippet.ChannelTitle),
			Position:    i,
		})
	}

	if len(videos) == 0 {
		span.Status = sentry.SpanStatusNotFound
		return nil, fmt.Errorf("playlist is empty or contains no accessible videos")
	}

	span.Status = sentry.SpanStatusOK
	span.SetData("videos_fetched", len(videos))
	span.SetData("total_videos", totalVideos)

	logger.Debugf("Fetched %d videos from playlist", len(videos))

	return &PlaylistResult{
		ID:          playlistID,
		Name:        playlistName,
		Videos:      videos,
		TotalVideos: totalVideos,
	}, nil
}

// GetMixPlaylistVideos returns videos from YouTube's auto-generated "RD" Mix
// playlist for seedVideoID, filtered to tracks under 12 minutes. It tries the
// YouTube Data API first; if fewer than 3 results come back (dynamic mixes are
// often not exposed via the API), it falls back to yt-dlp.
func GetMixPlaylistVideos(ctx context.Context, seedVideoID string) ([]VideoResponse, error) {
	logger := log.WithFields(log.Fields{
		"module":   "youtube",
		"function": "GetMixPlaylistVideos",
		"seed_id":  seedVideoID,
	})

	span := sentry.StartSpan(ctx, "youtube.get_mix_playlist")
	span.Description = "Fetch YouTube Mix playlist for radio"
	span.SetTag("seed_video_id", seedVideoID)
	defer span.Finish()

	// Tier 1: YouTube Data API
	apiResults, apiErr := fetchMixViaAPI(ctx, "RD"+seedVideoID, seedVideoID, logger)
	if apiErr != nil {
		logger.Debugf("Data API mix fetch failed: %v, falling back to yt-dlp", apiErr)
	} else if len(apiResults) >= 3 {
		span.Status = sentry.SpanStatusOK
		span.SetData("source", "api")
		span.SetData("count", len(apiResults))
		return apiResults, nil
	} else {
		logger.Debugf("Data API returned %d mix results, falling back to yt-dlp", len(apiResults))
	}

	// Tier 2: yt-dlp
	ytdlpResults, ytdlpErr := fetchMixViaYtdlp(ctx, seedVideoID, logger)
	if ytdlpErr != nil {
		span.Status = sentry.SpanStatusInternalError
		if apiErr != nil {
			return nil, fmt.Errorf("mix playlist failed: api: %v; yt-dlp: %v", apiErr, ytdlpErr)
		}
		return nil, fmt.Errorf("mix playlist yt-dlp failed (api returned %d results): %v", len(apiResults), ytdlpErr)
	}

	span.Status = sentry.SpanStatusOK
	span.SetData("source", "yt-dlp")
	span.SetData("count", len(ytdlpResults))
	return ytdlpResults, nil
}

func fetchMixViaAPI(ctx context.Context, playlistID, seedVideoID string, logger *log.Entry) ([]VideoResponse, error) {
	service, err := ytapi.NewService(ctx, option.WithAPIKey(config.Config.Youtube.APIKey))
	if err != nil {
		return nil, fmt.Errorf("creating YouTube client: %v", err)
	}

	itemsResp, err := service.PlaylistItems.List([]string{"snippet"}).
		PlaylistId(playlistID).
		MaxResults(25).
		Do()
	if err != nil {
		return nil, fmt.Errorf("playlistItems.list: %v", err)
	}

	videoIDs := make([]string, 0, len(itemsResp.Items))
	titleMap := make(map[string]string)
	channelMap := make(map[string]string)
	for _, item := range itemsResp.Items {
		vid := item.Snippet.ResourceId.VideoId
		if vid == "" || vid == seedVideoID {
			continue
		}
		videoIDs = append(videoIDs, vid)
		titleMap[vid] = html.UnescapeString(item.Snippet.Title)
		channelMap[vid] = html.UnescapeString(item.Snippet.ChannelTitle)
	}

	if len(videoIDs) == 0 {
		return nil, nil
	}

	detailsResp, err := service.Videos.List([]string{"contentDetails"}).Id(videoIDs...).Do()
	if err != nil {
		return nil, fmt.Errorf("videos.list: %v", err)
	}

	videos := make([]VideoResponse, 0, len(detailsResp.Items))
	for _, item := range detailsResp.Items {
		dur := parseYoutubeDuration(item.ContentDetails.Duration)
		if dur > 0 && dur <= 12*time.Minute {
			videos = append(videos, VideoResponse{
				Title:       titleMap[item.Id],
				VideoID:     item.Id,
				Duration:    dur,
				ChannelName: channelMap[item.Id],
			})
		}
	}

	return videos, nil
}

func fetchMixViaYtdlp(ctx context.Context, seedVideoID string, logger *log.Entry) ([]VideoResponse, error) {
	mixURL := fmt.Sprintf("https://www.youtube.com/watch?v=%s&list=RD%s", seedVideoID, seedVideoID)

	ytdlpCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ytdlpCtx,
		"yt-dlp",
		"--flat-playlist",
		"--print", "%(id)s",
		"--playlist-end", "25",
		"--socket-timeout", "10",
		"--no-warnings",
		mixURL,
	)

	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("yt-dlp flat-playlist: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	videoIDs := make([]string, 0, len(lines))
	for _, line := range lines {
		id := strings.TrimSpace(line)
		if id != "" && id != seedVideoID {
			videoIDs = append(videoIDs, id)
		}
	}

	if len(videoIDs) == 0 {
		return nil, fmt.Errorf("yt-dlp returned no video IDs")
	}

	service, err := ytapi.NewService(ctx, option.WithAPIKey(config.Config.Youtube.APIKey))
	if err != nil {
		return nil, fmt.Errorf("creating YouTube client for yt-dlp IDs: %v", err)
	}

	detailsResp, err := service.Videos.List([]string{"snippet", "contentDetails"}).Id(videoIDs...).Do()
	if err != nil {
		return nil, fmt.Errorf("videos.list for yt-dlp IDs: %v", err)
	}

	videos := make([]VideoResponse, 0, len(detailsResp.Items))
	for _, item := range detailsResp.Items {
		dur := parseYoutubeDuration(item.ContentDetails.Duration)
		if dur > 0 && dur <= 12*time.Minute {
			videos = append(videos, VideoResponse{
				Title:       html.UnescapeString(item.Snippet.Title),
				VideoID:     item.Id,
				Duration:    dur,
				ChannelName: html.UnescapeString(item.Snippet.ChannelTitle),
			})
		}
	}

	if len(videos) == 0 {
		return nil, fmt.Errorf("no tracks under 12 minutes in yt-dlp mix results")
	}

	return videos, nil
}

func Query(ctx context.Context, query string) []VideoResponse {
	logger := log.WithFields(log.Fields{"module": "youtube", "function": "Query"})

	// Start span for YouTube API search
	span := sentry.StartSpan(ctx, "youtube.search")
	span.Description = "Search YouTube API"
	span.SetTag("query", query)
	defer span.Finish()

	api_key := config.Config.Youtube.APIKey

	service, err := ytapi.NewService(ctx, option.WithAPIKey(api_key))
	if err != nil {
		logger.Errorf("error creating YouTube client: %v", err)
		sentry.CaptureException(err)
		span.Status = sentry.SpanStatusInternalError
		return []VideoResponse{}
	}

	call := service.Search.List([]string{"snippet"}).
		Q(query + " (official music video|official audio|lyrics|audio|Audio)").
		MaxResults(10).
		Type("video").
		VideoCategoryId("10")

	response, err := call.Do()
	if err != nil {
		logger.Errorf("error querying YouTube: %v", err)
		sentry.CaptureException(err)
		span.Status = sentry.SpanStatusInternalError
		return []VideoResponse{}
	}

	// Collect all video IDs for batch request
	videoIDs := make([]string, 0)
	videoMap := make(map[string]string)
	channelMap := make(map[string]string)

	for _, item := range response.Items {
		if item.Id.Kind == "youtube#video" {
			videoIDs = append(videoIDs, item.Id.VideoId)
			videoMap[item.Id.VideoId] = html.UnescapeString(item.Snippet.Title)
			channelMap[item.Id.VideoId] = html.UnescapeString(item.Snippet.ChannelTitle)
		}
	}

	// Batch request for all video details (single API call instead of N calls)
	if len(videoIDs) == 0 {
		return []VideoResponse{}
	}

	videoCall := service.Videos.List([]string{"contentDetails"}).Id(videoIDs...)
	videoResponse, err := videoCall.Do()
	if err != nil {
		logger.Errorf("error getting video details: %v", err)
		sentry.CaptureException(err)
		span.Status = sentry.SpanStatusInternalError
		return []VideoResponse{}
	}

	videos := make([]VideoResponse, 0)
	for _, item := range videoResponse.Items {
		durationISO := item.ContentDetails.Duration
		ytDuration := parseYoutubeDuration(durationISO)
		if ytDuration <= 12*time.Minute {
			videos = append(videos, VideoResponse{
				Title:       videoMap[item.Id],
				VideoID:     item.Id,
				Duration:    ytDuration,
				ChannelName: channelMap[item.Id],
			})
		}
	}

	span.Status = sentry.SpanStatusOK
	span.SetData("results_count", len(videos))
	logger.Tracef("found %d videos", len(videos))
	return videos
}

func GetVideoStream(ctx context.Context, videoResponse VideoResponse) (*YoutubeStream, error) {
	// Detached queue contexts have no deadline; distinguish contention from a
	// failed extraction so callers can defer instead of dropping a queue item.
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	select {
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrStreamBusy
	case streamExtractionSlots <- struct{}{}:
	}
	defer func() { <-streamExtractionSlots }()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logger := log.WithFields(log.Fields{"module": "youtube", "video_id": videoResponse.VideoID, "function": "GetVideoStream"})

	// Start span for yt-dlp execution
	span := sentry.StartSpan(ctx, "youtube.get_stream")
	span.Description = "Get video stream URL via yt-dlp"
	span.SetTag("video_id", videoResponse.VideoID)
	defer span.Finish()

	var output []byte
	var err error

	ytUrl := "https://www.youtube.com/watch?v=" + videoResponse.VideoID
	logger.Tracef("getting video stream for %s", ytUrl)
	for i := range 3 {
		cmd := exec.CommandContext(ctx, "yt-dlp",
			"-f", "bestaudio",
			"--no-playlist",
			"--socket-timeout", "10",
			"--extractor-retries", "1",
			"--no-audio-multistreams",
			"--no-cache-dir",
			"-g",
			"--no-warnings",
			ytUrl)
		cmd.WaitDelay = time.Second

		output, err = cmd.CombinedOutput()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			logger.WithFields(log.Fields{
				"attempt": i + 1,
				"error":   err,
				"output":  string(output),
			}).Error("yt-dlp command failed")

			if i == 2 {
				span.Status = sentry.SpanStatusInternalError
				// Age-restricted videos are expected failures — return a typed sentinel
				// so callers can show a user-friendly message without Sentry noise.
				if strings.Contains(string(output), "Sign in to confirm your age") {
					return nil, ErrAgeRestricted
				}
				sentry.CaptureException(fmt.Errorf("yt-dlp error after 3 attempts: %v, output: %s", err, string(output)))
				return nil, fmt.Errorf("%s", extractYtDlpReason(string(output)))
			}
			continue
		}
		break
	}

	streamUrl := strings.TrimSpace(string(output))

	span.Status = sentry.SpanStatusOK
	return &YoutubeStream{
		StreamURL: streamUrl,
		Title:     videoResponse.Title,
		VideoID:   videoResponse.VideoID,
	}, nil
}

// extractYtDlpReason parses yt-dlp combined output for a user-readable error reason.
// For extractor errors ("ERROR: [youtube] VIDEO_ID: reason"), strips the prefix and
// video ID to return just the human reason. For other errors, returns the message as-is.
// Falls back to "video unavailable" if no ERROR line is found.
func extractYtDlpReason(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ERROR: ") {
			continue
		}
		rest := strings.TrimPrefix(line, "ERROR: ")
		if strings.HasPrefix(rest, "[") {
			// Format: "[extractor] VIDEO_ID: reason" — strip both prefixes
			if idx := strings.Index(rest, "] "); idx != -1 {
				afterBracket := rest[idx+2:]
				parts := strings.SplitN(afterBracket, ": ", 2)
				if len(parts) == 2 && parts[1] != "" {
					return parts[1]
				}
			}
			// Bracket format didn't parse cleanly — skip rather than returning a raw video ID
			continue
		}
		// Non-extractor error — return as-is
		if rest != "" {
			return rest
		}
	}
	return "video unavailable"
}

func parseYoutubeDuration(iso string) time.Duration {
	iso = strings.TrimPrefix(strings.ToUpper(iso), "PT")
	var hours, minutes, seconds float64

	if i := strings.Index(iso, "H"); i > 0 {
		h, _ := strconv.ParseFloat(iso[:i], 64)
		hours = h
		iso = iso[i+1:]
	}
	if i := strings.Index(iso, "M"); i > 0 {
		m, _ := strconv.ParseFloat(iso[:i], 64)
		minutes = m
		iso = iso[i+1:]
	}
	if i := strings.Index(iso, "S"); i > 0 {
		s, _ := strconv.ParseFloat(iso[:i], 64)
		seconds = s
	}

	return time.Duration((hours*3600 + minutes*60 + seconds) * float64(time.Second)).Round(time.Second)
}

func TestYoutubeDlpWithOutput() (string, error) {
	cmd := exec.Command("yt-dlp",
		"-f", "bestaudio[ext=ogg]/bestaudio",
		"--no-check-formats",
		"--no-check-certificates",
		"--verbose",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ")

	output, err := cmd.Output()
	if err != nil {
		log.Errorf("error running yt-dlp: %v", err)
		return "", fmt.Errorf("error running yt-dlp: %v", err)
	}

	return string(output), nil
}
