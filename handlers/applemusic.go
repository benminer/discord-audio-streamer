package handlers

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	sentry "github.com/getsentry/sentry-go"
	log "github.com/sirupsen/logrus"

	"beatbot/applemusic"
	"beatbot/controller"
	"beatbot/sentryhelper"
	"beatbot/youtube"
)

// AppleMusicCollection represents an album or playlist for processing
type AppleMusicCollection struct {
	Type        string // "album", "playlist" or "artist"
	ID          string
	Name        string
	Artist      string // Only for albums
	Tracks      []applemusic.PlaylistTrackInfo
	TotalTracks int
}

// appleMusicTrackLimit caps how many tracks are queued from a single Apple
// Music collection. It matches the album/playlist scraping convention (15).
const appleMusicTrackLimit = 15

// lookupAppleMusicArtistTopSongs resolves an artist's top songs, using the
// injectable manager.appleMusicArtistLookup seam when set (tests) and
// applemusic.GetArtistTopSongs otherwise.
func (manager *Manager) lookupAppleMusicArtistTopSongs(ctx context.Context, country, artistID string) (*applemusic.ArtistTopSongs, error) {
	if manager.appleMusicArtistLookup != nil {
		return manager.appleMusicArtistLookup(ctx, country, artistID)
	}
	return applemusic.GetArtistTopSongs(ctx, country, artistID)
}

// appleMusicArtistCollectionName derives a display name for an artist's
// top-songs collection. GetArtistTopSongs returns only track metadata, so the
// artist name is taken from the first track's primary artist when available.
func appleMusicArtistCollectionName(tracks []applemusic.TrackInfo) string {
	for _, track := range tracks {
		if len(track.Artists) > 0 && track.Artists[0] != "" {
			return track.Artists[0]
		}
	}
	return "Top Songs"
}

// handleAppleMusicArtist processes an Apple Music artist by queuing their top songs
func (manager *Manager) handleAppleMusicArtist(ctx context.Context, interaction *Interaction, player *controller.GuildPlayer, req applemusic.AppleMusicRequest) {
	log.Debugf("Processing Apple Music artist: country=%s, artist=%s", req.Country, req.ArtistID)

	country := req.Country
	if country == "" {
		country = "us"
	}

	manager.SendFollowup(ctx, interaction, "", "Found an Apple Music artist, fetching top songs...", false)

	sentryhelper.AddBreadcrumb(ctx, &sentry.Breadcrumb{
		Category: "applemusic_artist",
		Message:  "Fetching Apple Music artist: " + req.ArtistID,
		Level:    sentry.LevelInfo,
	})

	result, err := manager.lookupAppleMusicArtistTopSongs(ctx, country, req.ArtistID)
	if err != nil {
		log.Errorf("Error fetching Apple Music artist: %v", err)
		sentryhelper.CaptureException(ctx, err)

		errMsg := err.Error()
		switch {
		case strings.Contains(errMsg, "404"):
			manager.SendFollowup(ctx, interaction, "", "That artist doesn't exist or has been deleted.", true)
		case strings.Contains(errMsg, "403"):
			manager.SendFollowup(ctx, interaction, "", "That artist is not accessible.", true)
		case strings.Contains(errMsg, "invalid artist ID"), strings.Contains(errMsg, "invalid country code"):
			manager.SendFollowup(ctx, interaction, "", "That Apple Music artist URL is invalid.", true)
		case strings.Contains(errMsg, "no playable top songs"), strings.Contains(errMsg, "no top songs"):
			manager.SendFollowup(ctx, interaction, "", "That artist has no playable top songs.", true)
		default:
			// Keep the raw error out of user-facing text; it is logged and
			// captured above.
			manager.SendFollowup(ctx, interaction, "", "Couldn't fetch that artist's top songs. Please try again shortly.", true)
		}
		return
	}

	if result == nil || len(result.Tracks) == 0 {
		manager.SendFollowup(ctx, interaction, "", "No top songs found for that artist.", true)
		return
	}

	tracks := result.Tracks

	// Cap consistent with the Apple album/playlist convention.
	if len(tracks) > appleMusicTrackLimit {
		tracks = tracks[:appleMusicTrackLimit]
	}

	playlistTracks := make([]applemusic.PlaylistTrackInfo, len(tracks))
	for i, track := range tracks {
		playlistTracks[i] = applemusic.PlaylistTrackInfo{
			TrackInfo: track,
			Position:  i,
		}
	}

	// Prefer the page artist name so a featured lead track cannot mislabel the
	// collection as that featured artist.
	artistName := result.Artist
	if artistName == "" {
		artistName = appleMusicArtistCollectionName(tracks)
	}

	sentryhelper.AddBreadcrumb(ctx, &sentry.Breadcrumb{
		Category: "applemusic_artist",
		Message:  fmt.Sprintf("Fetched %d top songs for artist '%s'", len(playlistTracks), artistName),
		Level:    sentry.LevelInfo,
		Data: map[string]interface{}{
			"artist_id":   req.ArtistID,
			"artist":      artistName,
			"track_count": len(playlistTracks),
		},
	})

	manager.handleAppleMusicCollection(ctx, interaction, player, AppleMusicCollection{
		Type:        "artist",
		ID:          req.ArtistID,
		Name:        artistName,
		Artist:      artistName,
		Tracks:      playlistTracks,
		TotalTracks: len(playlistTracks),
	})
}

func (manager *Manager) handleAppleMusicTrack(ctx context.Context, interaction *Interaction, player *controller.GuildPlayer, req applemusic.AppleMusicRequest) {
	log.Debugf("Processing Apple Music track: country=%s, album=%s, track=%s", req.Country, req.AlbumID, req.TrackID)

	// Use default country if not specified
	country := req.Country
	if country == "" {
		country = "us"
	}

	// Fetch track metadata from Apple Music
	trackInfo, err := applemusic.GetTrack(ctx, country, req.AlbumID, req.TrackID)
	if err != nil {
		log.Errorf("Error fetching Apple Music track: %v", err)
		sentryhelper.CaptureException(ctx, err)

		// Provide user-friendly error messages
		errMsg := err.Error()
		switch {
		case strings.Contains(errMsg, "404"):
			manager.SendFollowup(ctx, interaction, "", "That track doesn't exist or has been deleted.", true)
		case strings.Contains(errMsg, "403"):
			manager.SendFollowup(ctx, interaction, "", "That content is not accessible.", true)
		default:
			manager.SendFollowup(ctx, interaction, "", "Error fetching from Apple Music: "+errMsg, true)
		}
		return
	}

	artistsStr := strings.Join(trackInfo.Artists, ", ")
	youtubeQuery := artistsStr + " - " + trackInfo.Title
	log.Debugf("Converted Apple Music track '%s' by '%s' to YouTube query: %s", trackInfo.Title, artistsStr, youtubeQuery)

	manager.SendFollowup(ctx, interaction,
		"",
		fmt.Sprintf("Found **%s** by **%s** on Apple Music, searching YouTube...", trackInfo.Title, artistsStr),
		false)

	videos := youtube.Query(ctx, youtubeQuery)
	if len(videos) == 0 {
		log.Warnf("No YouTube results found for Apple Music track: %s", youtubeQuery)
		manager.SendFollowup(ctx, interaction,
			"",
			fmt.Sprintf("Couldn't find **%s** by **%s** on YouTube", trackInfo.Title, artistsStr),
			true)
		return
	}

	videos = manager.filterBlocked(interaction.GuildID, videos)
	if len(videos) == 0 {
		manager.SendFollowup(ctx, interaction, "",
			fmt.Sprintf("**%s** by **%s** is blocked from playing.", trackInfo.Title, artistsStr),
			true)
		return
	}

	video := videos[0]
	fallbacks := fallbackSlice(videos, 2)
	log.Debugf("Found YouTube match: %s (ID: %s)", video.Title, video.VideoID)

	firstSongQueued := player.IsEmpty() && !player.Player.IsPlaying() && player.GetCurrentSong() == nil

	var followUpMessage string
	if firstSongQueued {
		followUpMessage = fmt.Sprintf("Now playing the YouTube video titled: **%s** (also mention politely that playback could take a few seconds to start, since it's the first song)", video.Title)
	} else {
		followUpMessage = fmt.Sprintf("Now playing the YouTube video titled: **%s**", video.Title)
	}

	manager.SendFollowup(ctx, interaction, followUpMessage, followUpMessage, false)

	player.Add(ctx, video, interaction.Member.User.ID, interaction.Token, manager.AppID, fallbacks)
}

// handleAppleMusicAlbum processes an Apple Music album
func (manager *Manager) handleAppleMusicAlbum(ctx context.Context, interaction *Interaction, player *controller.GuildPlayer, req applemusic.AppleMusicRequest) {
	log.Debugf("Processing Apple Music album: country=%s, album=%s", req.Country, req.AlbumID)

	manager.SendFollowup(ctx, interaction, "", "Found an Apple Music album, fetching tracks...", false)

	sentryhelper.AddBreadcrumb(ctx, &sentry.Breadcrumb{
		Category: "applemusic_album",
		Message:  "Fetching Apple Music album: " + req.AlbumID,
		Level:    sentry.LevelInfo,
	})

	country := req.Country
	if country == "" {
		country = "us"
	}

	albumResult, err := applemusic.GetAlbumTracks(ctx, country, req.AlbumID)
	if err != nil {
		log.Errorf("Error fetching Apple Music album: %v", err)
		sentryhelper.CaptureException(ctx, err)

		errMsg := err.Error()
		switch {
		case strings.Contains(errMsg, "404"):
			manager.SendFollowup(ctx, interaction, "", "That album doesn't exist or has been deleted.", true)
		case strings.Contains(errMsg, "403"):
			manager.SendFollowup(ctx, interaction, "", "That album is not accessible.", true)
		case strings.Contains(errMsg, "no playable tracks"):
			manager.SendFollowup(ctx, interaction, "", "That album contains no playable tracks.", true)
		default:
			manager.SendFollowup(ctx, interaction, "", "Error fetching album from Apple Music: "+errMsg, true)
		}
		return
	}

	sentryhelper.AddBreadcrumb(ctx, &sentry.Breadcrumb{
		Category: "applemusic_album",
		Message:  fmt.Sprintf("Fetched %d tracks from album '%s' by %s", len(albumResult.Tracks), albumResult.Name, albumResult.Artist),
		Level:    sentry.LevelInfo,
		Data: map[string]interface{}{
			"album_id":     req.AlbumID,
			"album_name":   albumResult.Name,
			"artist":       albumResult.Artist,
			"track_count":  len(albumResult.Tracks),
			"total_tracks": albumResult.TotalTracks,
		},
	})

	manager.handleAppleMusicCollection(ctx, interaction, player, AppleMusicCollection{
		Type:        "album",
		ID:          req.AlbumID,
		Name:        albumResult.Name,
		Artist:      albumResult.Artist,
		Tracks:      albumResult.Tracks,
		TotalTracks: albumResult.TotalTracks,
	})
}

// handleAppleMusicPlaylist processes an Apple Music playlist
func (manager *Manager) handleAppleMusicPlaylist(ctx context.Context, interaction *Interaction, player *controller.GuildPlayer, req applemusic.AppleMusicRequest) {
	log.Debugf("Processing Apple Music playlist: country=%s, playlist=%s", req.Country, req.PlaylistID)

	manager.SendFollowup(ctx, interaction, "", "Found an Apple Music playlist, fetching tracks...", false)

	sentryhelper.AddBreadcrumb(ctx, &sentry.Breadcrumb{
		Category: "applemusic_playlist",
		Message:  "Fetching Apple Music playlist: " + req.PlaylistID,
		Level:    sentry.LevelInfo,
	})

	country := req.Country
	if country == "" {
		country = "us"
	}

	limit := 15

	playlistResult, err := applemusic.GetPlaylistTracks(ctx, country, req.PlaylistID, limit)
	if err != nil {
		log.Errorf("Error fetching Apple Music playlist: %v", err)
		sentryhelper.CaptureException(ctx, err)

		errMsg := err.Error()
		switch {
		case strings.Contains(errMsg, "404"):
			manager.SendFollowup(ctx, interaction, "", "That playlist doesn't exist or has been deleted.", true)
		case strings.Contains(errMsg, "403") || strings.Contains(errMsg, "private"):
			manager.SendFollowup(ctx, interaction, "", "That playlist is private. Make it public or use track URLs instead.", true)
		case strings.Contains(errMsg, "no playable tracks"):
			manager.SendFollowup(ctx, interaction, "", "That playlist contains no playable tracks.", true)
		default:
			manager.SendFollowup(ctx, interaction, "", "Error fetching playlist from Apple Music: "+errMsg, true)
		}
		return
	}

	sentryhelper.AddBreadcrumb(ctx, &sentry.Breadcrumb{
		Category: "applemusic_playlist",
		Message:  fmt.Sprintf("Fetched %d tracks from playlist '%s'", len(playlistResult.Tracks), playlistResult.Name),
		Level:    sentry.LevelInfo,
		Data: map[string]interface{}{
			"playlist_id":   req.PlaylistID,
			"playlist_name": playlistResult.Name,
			"track_count":   len(playlistResult.Tracks),
			"total_tracks":  playlistResult.TotalTracks,
		},
	})

	manager.handleAppleMusicCollection(ctx, interaction, player, AppleMusicCollection{
		Type:        "playlist",
		ID:          req.PlaylistID,
		Name:        playlistResult.Name,
		Tracks:      playlistResult.Tracks,
		TotalTracks: playlistResult.TotalTracks,
	})
}

// addTrackToQueue adds a resolved track to the player's queue, using the
// injectable manager.enqueueTrack seam when set (tests) and player.Add
// otherwise. Only the Apple collection pipeline uses this seam.
func (manager *Manager) addTrackToQueue(ctx context.Context, player *controller.GuildPlayer, video youtube.VideoResponse, userID, token, appID string) {
	if manager.enqueueTrack != nil {
		manager.enqueueTrack(ctx, player, video, userID, token, appID)
		return
	}
	player.Add(ctx, video, userID, token, appID, nil)
}

// handleAppleMusicCollection processes tracks from an Apple Music album or playlist
func (manager *Manager) handleAppleMusicCollection(ctx context.Context, interaction *Interaction, player *controller.GuildPlayer, collection AppleMusicCollection) {
	category := "applemusic_" + collection.Type

	breadcrumbData := map[string]interface{}{
		collection.Type + "_id":   collection.ID,
		collection.Type + "_name": collection.Name,
		"track_count":             len(collection.Tracks),
		"total_tracks":            collection.TotalTracks,
	}
	if collection.Artist != "" {
		breadcrumbData["artist"] = collection.Artist
	}

	sentryhelper.AddBreadcrumb(ctx, &sentry.Breadcrumb{
		Category: category,
		Message:  fmt.Sprintf("Fetched %d tracks from %s '%s'", len(collection.Tracks), collection.Type, collection.Name),
		Level:    sentry.LevelInfo,
		Data:     breadcrumbData,
	})

	searchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	searchSpan := sentry.StartSpan(searchCtx, "youtube.parallel_search")
	searchSpan.Description = fmt.Sprintf("Parallel YouTube search for Apple Music %s tracks", collection.Type)
	searchSpan.SetTag("track_count", strconv.Itoa(len(collection.Tracks)))

	results := make(chan searchResult, len(collection.Tracks))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 10)

	for i, track := range collection.Tracks {
		wg.Add(1)
		go func(position int, track applemusic.PlaylistTrackInfo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			artistsStr := strings.Join(track.Artists, ", ")
			query := artistsStr + " - " + track.Title

			videos := manager.searchYouTube(searchCtx, query)

			if len(videos) > 0 {
				results <- searchResult{
					Position: position,
					Video:    videos[0],
					Query:    query,
					Found:    true,
				}
			} else {
				log.Warnf("No YouTube results for Apple Music %s track: %s", collection.Type, query)
				results <- searchResult{
					Position: position,
					Query:    query,
					Found:    false,
				}
			}
		}(i, track)
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	var searchResults []searchResult
	for result := range results {
		searchResults = append(searchResults, result)
	}

	searchSpan.Finish()

	sort.Slice(searchResults, func(i, j int) bool {
		return searchResults[i].Position < searchResults[j].Position
	})

	var foundVideos []youtube.VideoResponse
	var notFoundQueries []string
	for _, r := range searchResults {
		if r.Found {
			foundVideos = append(foundVideos, r.Video)
		} else {
			notFoundQueries = append(notFoundQueries, r.Query)
		}
	}

	log.Debugf("Found %d/%d tracks on YouTube for Apple Music %s '%s'",
		len(foundVideos), len(collection.Tracks), collection.Type, collection.Name)

	// Filter never-play blocked videos before queuing.
	foundVideos = manager.filterBlocked(interaction.GuildID, foundVideos)

	if len(foundVideos) == 0 {
		manager.SendFollowup(ctx, interaction, "",
			fmt.Sprintf("Couldn't find any tracks from **%s** on YouTube", collection.Name),
			true)
		return
	}

	var collectionDescription string
	if collection.Type == "album" {
		collectionDescription = fmt.Sprintf("**%s** by **%s**", collection.Name, collection.Artist)
	} else {
		collectionDescription = fmt.Sprintf("**%s**", collection.Name)
	}

	summaryMsg := fmt.Sprintf("Adding %d/%d tracks from %s %s to the queue",
		len(foundVideos), collection.TotalTracks, collection.Type, collectionDescription)

	if len(notFoundQueries) > 0 {
		summaryMsg += fmt.Sprintf("\n\n⚠️ Couldn't find %d tracks on YouTube", len(notFoundQueries))
	}

	manager.SendFollowup(ctx, interaction, "", summaryMsg, false)

	for _, video := range foundVideos {
		manager.addTrackToQueue(ctx, player, video, interaction.Member.User.ID, interaction.Token, manager.AppID)
	}

	log.Infof("Queued %d tracks from Apple Music %s '%s' for user %s",
		len(foundVideos), collection.Type, collection.Name, interaction.Member.User.ID)
}
