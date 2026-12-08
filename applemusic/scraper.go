package applemusic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	log "github.com/sirupsen/logrus"
)

// maxArtistPageBytes bounds how much of an artist page is read into memory
// before parsing, so a hostile or unexpectedly large response cannot exhaust
// memory. Apple artist pages are a few MiB at most.
const maxArtistPageBytes = 5 << 20 // 5 MiB

// maxTrackPageBytes bounds how much of a track page is read into memory before
// parsing.
const maxTrackPageBytes = 5 << 20 // 5 MiB

// artistResolutionTimeout bounds the whole per-track artist-resolution phase so
// a slow or stuck lookup cannot hold the artist request open indefinitely.
const artistResolutionTimeout = 45 * time.Second

// artistRequestTimeout bounds the whole artist request (artist page fetch plus
// track resolution). artistResolutionTimeout bounds only the track phase.
const artistRequestTimeout = 60 * time.Second

var httpClient = &http.Client{
	Timeout: 10 * time.Second,
}

// artistHTTPClient is used only for artist pages. Its stricter redirect policy
// is kept off the shared client so existing album/playlist/track scrapes keep
// their current behavior.
var artistHTTPClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: appleRedirectPolicy,
}

// appleRedirectPolicy keeps artist-page redirects on HTTPS Apple hosts so an
// unexpected or hostile redirect cannot point the scrape at another origin.
func appleRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("stopped after 5 redirects")
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing non-HTTPS redirect to %q", req.URL.Scheme)
	}
	if !isAppleMusicHost(req.URL.Hostname()) {
		return fmt.Errorf("refusing redirect to non-Apple host %q", req.URL.Hostname())
	}
	return nil
}

// isAppleMusicHost reports whether host is an Apple Music host or an Apple
// subdomain.
func isAppleMusicHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "music.apple.com" || host == "itunes.apple.com" {
		return true
	}
	return strings.HasSuffix(host, ".apple.com")
}

// scrapeTrackInfo fetches an Apple Music page and extracts track metadata. The
// client and body limit are passed in so callers that must not use the shared
// client (for example artist top-song resolution) can supply a bounded,
// redirect-restricted one.
func scrapeTrackInfo(ctx context.Context, client *http.Client, maxBody int64, country, albumID, trackID string) (*TrackInfo, error) {
	url := fmt.Sprintf("https://music.apple.com/%s/album/%s?i=%s", country, albumID, trackID)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	// Set realistic User-Agent to avoid blocks
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	log.Tracef("Fetching Apple Music page: %s", url)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read track page: %w", err)
	}
	if int64(len(body)) > maxBody {
		return nil, fmt.Errorf("track page exceeds %d bytes", maxBody)
	}

	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to parse HTML: %w", err)
	}

	// Try JSON-LD first (most reliable)
	trackInfo, err := extractTrackFromJSONLD(doc, trackID)
	if err == nil {
		log.Debugf("Extracted track info from JSON-LD: %s by %v", trackInfo.Title, trackInfo.Artists)
		return trackInfo, nil
	}

	log.Debugf("JSON-LD extraction failed (%v), trying Open Graph fallback", err)

	// Fallback to Open Graph tags. Open Graph only exposes page-level data, so
	// no per-recording id is available and identity is left unverified.
	trackInfo, err = extractFromOpenGraph(doc)
	if err != nil {
		return nil, fmt.Errorf("failed to extract metadata: %w", err)
	}

	log.Debugf("Extracted track info from Open Graph: %s by %v", trackInfo.Title, trackInfo.Artists)
	return trackInfo, nil
}

// extractTrackFromJSONLD parses JSON-LD structured data and returns the track
// that the requested track id selects.
//
// Observed public track pages expose a MusicComposition whose nested audio is a
// MusicRecording (one per page); some pages expose a top-level MusicRecording.
// The track-specific identity is the recording's own URL, ending in
// /song/<slug>/<trackID> (or carrying ?i=). Canonical/og:url are bare album
// URLs and are never used as proof. The recording whose own URL id matches the
// requested id is used; if none matches, or more than one does, the page fails
// closed so a same-title recording cannot be misattributed.
func extractTrackFromJSONLD(doc *goquery.Document, trackID string) (*TrackInfo, error) {
	var recordings []*TrackInfo

	doc.Find("script[type='application/ld+json']").Each(func(i int, s *goquery.Selection) {
		var data map[string]interface{}
		if err := json.Unmarshal([]byte(s.Text()), &data); err != nil {
			log.Tracef("Failed to parse JSON-LD block %d: %v", i, err)
			return
		}

		switch typeVal, _ := data["@type"].(string); typeVal {
		case "MusicRecording":
			if info := recordingInfo(data); info != nil {
				recordings = append(recordings, info)
			}
		case "MusicComposition":
			// The recording is nested under "audio" (a single object on the
			// observed pages). Only the recording's own URL/@id is used for
			// identity; the composition URL is never substituted.
			switch audio := data["audio"].(type) {
			case map[string]interface{}:
				if info := recordingInfo(audio); info != nil {
					recordings = append(recordings, info)
				}
			case []interface{}:
				for _, a := range audio {
					audioObj, ok := a.(map[string]interface{})
					if !ok {
						continue
					}
					if info := recordingInfo(audioObj); info != nil {
						recordings = append(recordings, info)
					}
				}
			}
		}
	})

	if len(recordings) == 0 {
		return nil, errors.New("no JSON-LD track data found")
	}

	var matched []*TrackInfo
	for _, info := range recordings {
		if id := trackIDFromURL(info.URL); id != "" && id == trackID {
			matched = append(matched, info)
		}
	}

	var selected *TrackInfo
	switch {
	case len(matched) == 1:
		selected = matched[0]
	case len(matched) > 1:
		return nil, errors.New("multiple JSON-LD recordings matched the requested track")
	default:
		return nil, errors.New("no JSON-LD recording matched the requested track")
	}

	if len(selected.Artists) == 0 {
		return nil, errors.New("no artist data found in JSON-LD")
	}

	return selected, nil
}

// recordingInfo builds a track from a JSON-LD recording node. It returns nil
// when the node has no title.
func recordingInfo(data map[string]interface{}) *TrackInfo {
	title := getString(data, "name")
	if title == "" {
		return nil
	}

	info := &TrackInfo{
		Title: title,
		URL:   getString(data, "url"),
	}
	if info.URL == "" {
		info.URL = getString(data, "@id")
	}

	if artistData, ok := data["byArtist"].(map[string]interface{}); ok {
		if artistName := getString(artistData, "name"); artistName != "" {
			info.Artists = []string{artistName}
		}
	} else if artistArray, ok := data["byArtist"].([]interface{}); ok {
		artists := []string{}
		for _, a := range artistArray {
			if artistMap, ok := a.(map[string]interface{}); ok {
				if name := getString(artistMap, "name"); name != "" {
					artists = append(artists, name)
				}
			}
		}
		if len(artists) > 0 {
			info.Artists = artists
		}
	}

	if albumData, ok := data["inAlbum"].(map[string]interface{}); ok {
		info.Album = getString(albumData, "name")
	}

	return info
}

// trackIDFromURL returns the track id carried by a recording's own Apple URL.
// The URL must be an absolute HTTPS URL on an Apple Music host; the id comes
// from the ?i= query and/or the trailing numeric id of a /song/<slug>/<id>
// path, and a contradictory pair is rejected. Page-level canonical URLs are not
// used.
func trackIDFromURL(rawURL string) string {
	parsed, ok := trustedAppleURL(rawURL)
	if !ok {
		return ""
	}

	queryID := parsed.Query().Get("i")
	if queryID != "" && !appleNumericIDRegex.MatchString(queryID) {
		return ""
	}
	pathID := songPathID(parsed.Path)

	if queryID != "" && pathID != "" {
		if queryID != pathID {
			return ""
		}
		return queryID
	}
	if queryID != "" {
		return queryID
	}
	return pathID
}

// trustedAppleURL parses rawURL and reports whether it is an absolute HTTPS URL
// on an Apple Music host.
func trustedAppleURL(rawURL string) (*neturl.URL, bool) {
	if rawURL == "" {
		return nil, false
	}
	parsed, err := neturl.Parse(rawURL)
	if err != nil {
		return nil, false
	}
	if parsed.Scheme != "https" {
		return nil, false
	}
	host := strings.ToLower(parsed.Hostname())
	switch host {
	case "music.apple.com", "itunes.apple.com":
		return parsed, true
	}
	if strings.HasSuffix(host, ".music.apple.com") || strings.HasSuffix(host, ".itunes.apple.com") {
		return parsed, true
	}
	return nil, false
}

// songPathID returns the trailing numeric id of a /song/<slug>/<id> path, or "".
func songPathID(path string) string {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	songIdx := -1
	for i, seg := range segments {
		if seg == "song" {
			songIdx = i
			break
		}
	}
	if songIdx < 0 {
		return ""
	}
	for j := len(segments) - 1; j > songIdx; j-- {
		if appleNumericIDRegex.MatchString(segments[j]) {
			return segments[j]
		}
	}
	return ""
}

// extractFromOpenGraph extracts metadata from Open Graph meta tags
func extractFromOpenGraph(doc *goquery.Document) (*TrackInfo, error) {
	title, _ := doc.Find("meta[property='og:title']").Attr("content")
	if title == "" {
		// Try alternative meta tag
		title, _ = doc.Find("meta[name='twitter:title']").Attr("content")
	}

	// Try to find artist from various possible meta tags
	var artist string
	artist, _ = doc.Find("meta[property='music:musician']").Attr("content")
	if artist == "" {
		artist, _ = doc.Find("meta[property='music:musician_description']").Attr("content")
	}
	if artist == "" {
		artist, _ = doc.Find("meta[name='music:musician']").Attr("content")
	}

	// Try to find album
	album, _ := doc.Find("meta[property='music:album']").Attr("content")
	if album == "" {
		album, _ = doc.Find("meta[property='og:description']").Attr("content")
		// Description might contain "Song · Album · Year", try to extract album
		if strings.Contains(album, "·") {
			parts := strings.Split(album, "·")
			if len(parts) >= 2 {
				album = strings.TrimSpace(parts[1])
			}
		}
	}

	if title == "" {
		return nil, errors.New("no title found in Open Graph tags")
	}

	// If we still don't have artist, try extracting from page title or description
	if artist == "" {
		pageTitle, _ := doc.Find("title").First().Html()
		// Apple Music titles are often formatted as "Track Name - Artist Name"
		if strings.Contains(pageTitle, " - ") {
			parts := strings.Split(pageTitle, " - ")
			if len(parts) >= 2 {
				artist = strings.TrimSpace(parts[1])
				// Remove "on Apple Music" suffix if present
				artist = strings.TrimSuffix(artist, " on Apple Music")
			}
		}
	}

	if artist == "" {
		return nil, errors.New("no artist found in Open Graph tags or page title")
	}

	return &TrackInfo{
		Title:   title,
		Artists: []string{artist},
		Album:   album,
	}, nil
}

// getString safely extracts a string value from a map
func getString(data map[string]interface{}, key string) string {
	if val, ok := data[key].(string); ok {
		return val
	}
	return ""
}

// scrapeAlbumTracks fetches Apple Music album page and extracts track list
func scrapeAlbumTracks(ctx context.Context, country, albumID string) (*AlbumResult, error) {
	url := fmt.Sprintf("https://music.apple.com/%s/album/%s", country, albumID)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	log.Tracef("Fetching Apple Music album page: %s", url)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to parse HTML: %w", err)
	}

	albumResult, err := extractAlbumFromJSONLD(doc)
	if err == nil {
		log.Debugf("Extracted album info from JSON-LD: %s by %s (%d tracks)",
			albumResult.Name, albumResult.Artist, len(albumResult.Tracks))
		return albumResult, nil
	}

	log.Debugf("JSON-LD extraction failed (%v), trying HTML fallback", err)
	return extractAlbumFromHTML(doc)
}

// extractAlbumFromJSONLD parses JSON-LD MusicAlbum structured data
func extractAlbumFromJSONLD(doc *goquery.Document) (*AlbumResult, error) {
	var albumResult *AlbumResult

	doc.Find("script[type='application/ld+json']").EachWithBreak(func(i int, s *goquery.Selection) bool {
		var data map[string]interface{}
		if err := json.Unmarshal([]byte(s.Text()), &data); err != nil {
			return true
		}

		if typeVal, ok := data["@type"].(string); !ok || typeVal != "MusicAlbum" {
			return true
		}

		albumName := getString(data, "name")
		if albumName == "" {
			return true
		}

		artistName := "Unknown Artist"
		if artistData, ok := data["byArtist"].(map[string]interface{}); ok {
			if name := getString(artistData, "name"); name != "" {
				artistName = name
			}
		}

		totalTracks := 0
		if numTracks, ok := data["numTracks"].(float64); ok {
			totalTracks = int(numTracks)
		}

		albumResult = &AlbumResult{
			Name:        albumName,
			Artist:      artistName,
			TotalTracks: totalTracks,
			Tracks:      []PlaylistTrackInfo{},
		}

		if trackArray, ok := data["track"].([]interface{}); ok {
			limit := 15
			if len(trackArray) < limit {
				limit = len(trackArray)
			}

			for i := 0; i < limit; i++ {
				trackData, ok := trackArray[i].(map[string]interface{})
				if !ok {
					continue
				}

				trackName := getString(trackData, "name")
				if trackName == "" {
					continue
				}

				trackArtists := []string{artistName}
				if trackArtistData, ok := trackData["byArtist"].(map[string]interface{}); ok {
					if name := getString(trackArtistData, "name"); name != "" {
						trackArtists = []string{name}
					}
				}

				position := i
				if pos, ok := trackData["position"].(float64); ok {
					position = int(pos) - 1
				}

				albumResult.Tracks = append(albumResult.Tracks, PlaylistTrackInfo{
					TrackInfo: TrackInfo{
						Title:   trackName,
						Artists: trackArtists,
						Album:   albumName,
					},
					Position: position,
				})
			}
		}

		return false
	})

	if albumResult == nil {
		return nil, errors.New("no JSON-LD MusicAlbum data found")
	}

	if len(albumResult.Tracks) == 0 {
		return nil, errors.New("no tracks found in album JSON-LD")
	}

	return albumResult, nil
}

// extractAlbumFromHTML extracts album data from HTML (fallback method)
func extractAlbumFromHTML(doc *goquery.Document) (*AlbumResult, error) {
	albumName, _ := doc.Find("meta[property='og:title']").Attr("content")
	if albumName == "" {
		return nil, errors.New("no album name found in HTML")
	}

	artistName, _ := doc.Find("meta[property='music:musician']").Attr("content")
	if artistName == "" {
		artistName = "Unknown Artist"
	}

	tracks := []PlaylistTrackInfo{}
	doc.Find(".songs-list-row, .track-list-item").Each(func(i int, s *goquery.Selection) {
		if i >= 15 {
			return
		}

		trackName := strings.TrimSpace(s.Find(".song-name, .track-title").Text())
		if trackName == "" {
			return
		}

		trackArtist := strings.TrimSpace(s.Find(".by-line, .artist-name").Text())
		if trackArtist == "" {
			trackArtist = artistName
		}

		tracks = append(tracks, PlaylistTrackInfo{
			TrackInfo: TrackInfo{
				Title:   trackName,
				Artists: []string{trackArtist},
				Album:   albumName,
			},
			Position: i,
		})
	})

	if len(tracks) == 0 {
		return nil, errors.New("no tracks found in HTML")
	}

	return &AlbumResult{
		Name:        albumName,
		Artist:      artistName,
		Tracks:      tracks,
		TotalTracks: len(tracks),
	}, nil
}

// scrapePlaylistTracks fetches Apple Music playlist page and extracts track list
func scrapePlaylistTracks(ctx context.Context, country, playlistID string, limit int) (*PlaylistResult, error) {
	url := fmt.Sprintf("https://music.apple.com/%s/playlist/%s", country, playlistID)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	log.Tracef("Fetching Apple Music playlist page: %s", url)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to parse HTML: %w", err)
	}

	playlistResult, err := extractPlaylistFromJSONLD(doc, limit)
	if err == nil {
		log.Debugf("Extracted playlist info from JSON-LD: %s (%d tracks)",
			playlistResult.Name, len(playlistResult.Tracks))
		return playlistResult, nil
	}

	log.Debugf("JSON-LD extraction failed (%v), trying HTML fallback", err)
	return extractPlaylistFromHTML(doc, limit)
}

// extractPlaylistFromJSONLD parses JSON-LD MusicPlaylist structured data
func extractPlaylistFromJSONLD(doc *goquery.Document, limit int) (*PlaylistResult, error) {
	var playlistResult *PlaylistResult

	doc.Find("script[type='application/ld+json']").EachWithBreak(func(i int, s *goquery.Selection) bool {
		var data map[string]interface{}
		if err := json.Unmarshal([]byte(s.Text()), &data); err != nil {
			return true
		}

		if typeVal, ok := data["@type"].(string); !ok || typeVal != "MusicPlaylist" {
			return true
		}

		playlistName := getString(data, "name")
		if playlistName == "" {
			return true
		}

		totalTracks := 0
		if numTracks, ok := data["numTracks"].(float64); ok {
			totalTracks = int(numTracks)
		}

		playlistResult = &PlaylistResult{
			Name:        playlistName,
			TotalTracks: totalTracks,
			Tracks:      []PlaylistTrackInfo{},
		}

		if trackArray, ok := data["track"].([]interface{}); ok {
			maxTracks := limit
			if len(trackArray) < maxTracks {
				maxTracks = len(trackArray)
			}

			for i := 0; i < maxTracks; i++ {
				trackData, ok := trackArray[i].(map[string]interface{})
				if !ok {
					continue
				}

				trackName := getString(trackData, "name")
				if trackName == "" {
					continue
				}

				artists := []string{"Unknown Artist"}
				if artistData, ok := trackData["byArtist"].(map[string]interface{}); ok {
					if name := getString(artistData, "name"); name != "" {
						artists = []string{name}
					}
				}

				playlistResult.Tracks = append(playlistResult.Tracks, PlaylistTrackInfo{
					TrackInfo: TrackInfo{
						Title:   trackName,
						Artists: artists,
					},
					Position: i,
				})
			}
		}

		return false
	})

	if playlistResult == nil {
		return nil, errors.New("no JSON-LD MusicPlaylist data found")
	}

	if len(playlistResult.Tracks) == 0 {
		return nil, errors.New("no tracks found in playlist JSON-LD")
	}

	return playlistResult, nil
}

// extractPlaylistFromHTML extracts playlist data from HTML (fallback method)
func extractPlaylistFromHTML(doc *goquery.Document, limit int) (*PlaylistResult, error) {
	playlistName, _ := doc.Find("meta[property='og:title']").Attr("content")
	if playlistName == "" {
		return nil, errors.New("no playlist name found in HTML")
	}

	tracks := []PlaylistTrackInfo{}
	doc.Find(".songs-list-row, .track-list-item").Each(func(i int, s *goquery.Selection) {
		if i >= limit {
			return
		}

		trackName := strings.TrimSpace(s.Find(".song-name, .track-title").Text())
		if trackName == "" {
			return
		}

		artistName := strings.TrimSpace(s.Find(".by-line, .artist-name").Text())
		if artistName == "" {
			artistName = "Unknown Artist"
		}

		tracks = append(tracks, PlaylistTrackInfo{
			TrackInfo: TrackInfo{
				Title:   trackName,
				Artists: []string{artistName},
			},
			Position: i,
		})
	})

	if len(tracks) == 0 {
		return nil, errors.New("no tracks found in HTML")
	}

	return &PlaylistResult{
		Name:        playlistName,
		Tracks:      tracks,
		TotalTracks: len(tracks),
	}, nil
}

// scrapeArtistTopSongs fetches an Apple Music artist page and extracts the
// artist's top songs plus the page artist name.
//
// Apple does not publish or guarantee the artist page markup. Extraction is
// based on observed public pages:
//   - serialized-server-data (the SPA state blob): a shelf explicitly labeled
//     "Top Songs". Unlabeled track lists (for example the flat trackLockup
//     shape) are not treated as top songs.
//   - HTML fallback: album/playlist row selectors scoped to a verified "Top
//     Songs" section; without such a section it fails closed.
//
// Per-track artist attribution is not present in the blob, so each song's
// artist is resolved through the existing track scraper (GetTrack). When a
// song's artist cannot be determined the call fails with a clear error rather
// than guessing from the page.
func scrapeArtistTopSongs(ctx context.Context, country, artistID string) (*ArtistTopSongs, error) {
	url := fmt.Sprintf("https://music.apple.com/%s/artist/%s", country, artistID)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	log.Tracef("Fetching Apple Music artist page: %s", url)

	resp, err := artistHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxArtistPageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read artist page: %w", err)
	}
	if len(body) > maxArtistPageBytes {
		return nil, fmt.Errorf("artist page exceeds %d bytes", maxArtistPageBytes)
	}

	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to parse HTML: %w", err)
	}

	artistName := artistNameFromPage(doc)

	refs, err := extractArtistTopSongRefsFromSerializedData(doc, artistID)
	if err == nil {
		tracks, resolveErr := resolveArtistTopSongArtists(ctx, country, refs)
		if resolveErr != nil {
			// A verified Top Songs shelf was found but its artists could not be
			// determined; fail closed rather than queue misattributed songs.
			return nil, resolveErr
		}
		log.Debugf("Extracted %d artist top songs from serialized-server-data", len(tracks))
		return &ArtistTopSongs{Artist: artistName, Tracks: tracks}, nil
	}
	if !errors.Is(err, errTopSongsAbsent) {
		// Ambiguous or conflicting serialized data must fail closed; only a
		// genuinely absent/unrecognized structure falls back to HTML.
		return nil, err
	}

	log.Debugf("top songs structure absent (%v), trying scoped HTML", err)

	tracks, err := extractArtistTopSongsFromHTML(doc, artistID)
	if err != nil {
		return nil, err
	}
	return &ArtistTopSongs{Artist: artistName, Tracks: tracks}, nil
}

// artistNameFromPage returns the artist name shown on the page. It reads the
// JSON-LD MusicGroup name (present on artist pages even though its track list
// ships empty) and falls back to the music:musician meta tag.
func artistNameFromPage(doc *goquery.Document) string {
	var name string
	doc.Find("script[type='application/ld+json']").EachWithBreak(func(i int, s *goquery.Selection) bool {
		var data map[string]interface{}
		if err := json.Unmarshal([]byte(s.Text()), &data); err != nil {
			return true
		}
		if typeVal, _ := data["@type"].(string); typeVal != "MusicGroup" && typeVal != "MusicArtist" {
			return true
		}
		if n := getString(data, "name"); n != "" {
			name = n
			return false
		}
		return true
	})
	if name != "" {
		return name
	}
	if meta, ok := doc.Find("meta[property='music:musician']").Attr("content"); ok {
		return strings.TrimSpace(meta)
	}
	return ""
}

// serializedTrackRef is a top-song reference parsed from the artist page
// before its artist is resolved.
type serializedTrackRef struct {
	Title   string
	AlbumID string
	TrackID string
}

// extractArtistTopSongRefsFromSerializedData extracts top-song references from
// Apple Music's embedded SPA state blob (script#serialized-server-data).
//
// Apple's artist page does not put top songs in JSON-LD (its MusicGroup
// tracks/albums arrays ship empty); the songs live in this undocumented blob.
// Every section carries its own id of the form
// "artists_<artistID>_default.marker.<SectionName>[-<Layout>]"; the Top Songs
// section's id contains the exact TopSongs token. Detection is therefore by
// section id bound to the requested artist id, which covers both observed
// layouts (a nested items[].tracks wrapper and a flat list of trackLockup
// items). It never relies on position or display text, and absent, duplicate or
// ambiguous sections fail closed.
//
// The blob carries no reliable per-track artist, so only title and IDs are
// returned here; artists are resolved separately.
// errTopSongsAbsent marks a serialized-data failure that means "no usable Top
// Songs structure here", so an HTML fallback is allowed. Any other error is
// terminal: ambiguous or conflicting data must fail closed.
var errTopSongsAbsent = errors.New("top songs structure absent")

// absentError carries an "absent structure" failure while keeping its original
// message and matching errors.Is(err, errTopSongsAbsent).
type absentError struct{ msg string }

func (e absentError) Error() string        { return e.msg }
func (e absentError) Is(target error) bool { return target == errTopSongsAbsent }

// topSongsAbsent builds an absent-structure error with the given message.
func topSongsAbsent(msg string) error { return absentError{msg: msg} }

func extractArtistTopSongRefsFromSerializedData(doc *goquery.Document, artistID string) ([]serializedTrackRef, error) {
	raw := serializedServerData(doc)
	if raw == "" {
		return nil, topSongsAbsent("no serialized-server-data found")
	}

	var root interface{}
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		// Malformed serialized data fails closed; it is not an HTML fallback.
		return nil, fmt.Errorf("failed to parse serialized-server-data: %w", err)
	}

	sections := findTopSongsSections(root, artistID)
	switch len(sections) {
	case 0:
		return nil, topSongsAbsent("no verified top songs section found")
	case 1:
	default:
		return nil, errors.New("multiple top songs sections found")
	}

	items := shelfTrackItems(sections[0])
	if len(items) == 0 {
		return nil, errors.New("no top songs found in serialized-server-data")
	}

	refs := make([]serializedTrackRef, 0, len(items))
	seen := make(map[string]serializedTrackRef, len(items))
	for _, item := range items {
		if len(refs) >= 15 {
			break
		}
		obj, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		ref, err := serializedTrackRefFrom(obj)
		if err != nil {
			return nil, err
		}
		if ref.Title == "" {
			continue
		}
		// Identical repeated track ids are a rendering artifact; keep the first
		// and drop the rest. Conflicting title or album for one id fails closed.
		if ref.TrackID != "" {
			if prev, ok := seen[ref.TrackID]; ok {
				if prev.Title != ref.Title || prev.AlbumID != ref.AlbumID {
					return nil, fmt.Errorf("conflicting metadata for top song id %q", ref.TrackID)
				}
				continue
			}
			seen[ref.TrackID] = ref
		}
		refs = append(refs, ref)
	}

	if len(refs) == 0 {
		return nil, errors.New("no top songs found in serialized-server-data")
	}

	return refs, nil
}

// resolveArtistTopSongArtists resolves each top-song reference's artist through
// the existing track scraper, using the bounded, redirect-restricted artist
// client. It is bounded to the reference count (already capped at 15) and by a
// total deadline, and it fails closed with a clear error when a song's artist
// cannot be determined or the resolved track does not match the reference.
func resolveArtistTopSongArtists(ctx context.Context, country string, refs []serializedTrackRef) ([]TrackInfo, error) {
	resolveCtx, cancel := context.WithTimeout(ctx, artistResolutionTimeout)
	defer cancel()

	tracks := make([]TrackInfo, 0, len(refs))
	for _, ref := range refs {
		if err := resolveCtx.Err(); err != nil {
			return nil, fmt.Errorf("artist top song resolution timed out: %w", err)
		}

		if !appleNumericIDRegex.MatchString(ref.AlbumID) || !appleNumericIDRegex.MatchString(ref.TrackID) {
			return nil, fmt.Errorf("cannot determine artist for top song %q", ref.Title)
		}

		info, err := getTrackWithClient(resolveCtx, artistHTTPClient, country, ref.AlbumID, ref.TrackID)
		if err != nil {
			return nil, fmt.Errorf("cannot determine artist for top song %q: %w", ref.Title, err)
		}
		if info == nil {
			return nil, fmt.Errorf("cannot determine artist for top song %q", ref.Title)
		}
		matches, verifiable := trackIdentity(ref, info)
		if !verifiable {
			return nil, fmt.Errorf("cannot verify track identity for top song %q", ref.Title)
		}
		if !matches {
			// The album page can expose a different first recording; do not
			// attach its artist to this reference.
			return nil, fmt.Errorf("top song %q did not match the resolved track", ref.Title)
		}
		if len(info.Artists) == 0 {
			return nil, fmt.Errorf("cannot determine artist for top song %q", ref.Title)
		}

		tracks = append(tracks, TrackInfo{
			Title:   ref.Title,
			Artists: info.Artists,
			Album:   info.Album,
		})
	}
	return tracks, nil
}

// trackIdentity reports whether a resolved track matches its reference and
// whether a verifiable track id was available. Identity requires the exact
// title and the recording's own Apple URL to carry the reference's track id
// (via ?i= or /song/<slug>/<id>). Without a verifiable id the track cannot be
// trusted (title alone is not proof), so the caller must fail closed.
func trackIdentity(ref serializedTrackRef, info *TrackInfo) (matches, verifiable bool) {
	if info.URL == "" {
		return false, false
	}
	id := trackIDFromURL(info.URL)
	if id == "" {
		return false, false
	}
	if info.Title != ref.Title || id != ref.TrackID {
		return false, true
	}
	return true, true
}

// serializedTrackRefFrom builds a top-song reference from a serialized track
// node. The track id comes from the node's numeric "id" and the ?i= query on
// its URL (contentDescriptor.url is the observed location); if both are present
// and disagree the reference is rejected rather than guessed. The album id
// comes from the track URL or an album subtitle link.
func serializedTrackRefFrom(obj map[string]interface{}) (serializedTrackRef, error) {
	title := serializedTrackTitle(obj)
	if title == "" {
		return serializedTrackRef{}, nil
	}

	ref := serializedTrackRef{Title: title}

	idFromField := ""
	switch id := obj["id"].(type) {
	case string:
		idFromField = id
	case float64:
		idFromField = strconv.FormatInt(int64(id), 10)
	}

	// The album id lives on a track URL. The observed fixture nests it under
	// contentDescriptor.url; a top-level url and album subtitle links are also
	// tolerated.
	var candidateURLs []string
	if rawURL, ok := obj["url"].(string); ok && rawURL != "" {
		candidateURLs = append(candidateURLs, rawURL)
	}
	if descriptor, ok := obj["contentDescriptor"].(map[string]interface{}); ok {
		if rawURL, ok := descriptor["url"].(string); ok && rawURL != "" {
			candidateURLs = append(candidateURLs, rawURL)
		}
	}
	if links, ok := obj["subtitleLinks"].([]interface{}); ok {
		for _, link := range links {
			linkObj, ok := link.(map[string]interface{})
			if !ok {
				continue
			}
			if rawURL, ok := linkObj["url"].(string); ok && rawURL != "" {
				candidateURLs = append(candidateURLs, rawURL)
			}
		}
	}

	idFromURL := ""
	for _, rawURL := range candidateURLs {
		if parsed, err := neturl.Parse(rawURL); err == nil && idFromURL == "" {
			idFromURL = parsed.Query().Get("i")
		}
		if ref.AlbumID == "" {
			if matches := albumRegex.FindStringSubmatch(rawURL); len(matches) > 1 {
				ref.AlbumID = matches[1]
			}
		}
	}

	if idFromField != "" && idFromURL != "" && idFromField != idFromURL {
		return serializedTrackRef{}, fmt.Errorf("conflicting track id for top song %q", title)
	}

	// Prefer the track id carried on the URL, which is the track the page
	// actually references.
	ref.TrackID = idFromURL
	if ref.TrackID == "" {
		ref.TrackID = idFromField
	}

	return ref, nil
}

// serializedServerData returns the text of the serialized-server-data script
// element, or "" when the page has none.
func serializedServerData(doc *goquery.Document) string {
	var raw string
	doc.Find("script").EachWithBreak(func(i int, s *goquery.Selection) bool {
		if id, _ := s.Attr("id"); id == "serialized-server-data" {
			raw = s.Text()
			return false
		}
		return true
	})
	return raw
}

// findTopSongsSections walks the decoded serialized-server-data for section
// nodes whose id is bound to artistID and contains the exact TopSongs token.
func findTopSongsSections(node interface{}, artistID string) []map[string]interface{} {
	var found []map[string]interface{}
	walkJSON(node, func(v map[string]interface{}) {
		if id, ok := v["id"].(string); ok && isTopSongsSectionID(id, artistID) {
			found = append(found, v)
		}
	})
	return found
}

// walkJSON visits every object in a decoded JSON value.
func walkJSON(node interface{}, visit func(map[string]interface{})) {
	switch v := node.(type) {
	case map[string]interface{}:
		visit(v)
		for _, child := range v {
			walkJSON(child, visit)
		}
	case []interface{}:
		for _, child := range v {
			walkJSON(child, visit)
		}
	}
}

// isTopSongsSectionID reports whether a section id has the observed structure
// "artists_<artistID>_default.marker.<SectionName>[-<Layout>]" bound to the
// requested artist id, with TopSongs as an exact dot-delimited segment of the
// section name. The artist id must appear at its structural position (right
// after "artists_"), so a decoy such as
// "artists_999_default.marker.TopSongs-271256" never matches artist 271256, and
// TopSongsExtra or another section never matches.
func isTopSongsSectionID(id, artistID string) bool {
	if artistID == "" {
		return false
	}
	if !strings.HasPrefix(id, "artists_"+artistID+"_") {
		return false
	}

	const marker = ".marker."
	markerIdx := strings.Index(id, marker)
	if markerIdx < 0 {
		return false
	}
	section := id[markerIdx+len(marker):]
	if dash := strings.Index(section, "-"); dash >= 0 {
		section = section[:dash]
	}
	// Only the observed exact marker paths are accepted: the flat TopSongs
	// section and the nested shelfgroup.FeaturedContent.TopSongs section. Any
	// other section name (for example Not.TopSongs) never matches.
	switch section {
	case "TopSongs", "shelfgroup.FeaturedContent.TopSongs":
		return true
	}
	return false
}

// isTopSongsLabel reports whether a label is exactly "Top Songs"
// (case-insensitive). A substring match would accept labels such as
// "Not Top Songs" and queue an unrelated shelf.
func isTopSongsLabel(label string) bool {
	return strings.EqualFold(strings.TrimSpace(label), "top songs")
}

// shelfTrackItems returns the track items of a top songs section, requiring an
// exclusive shape: itemKind artistFeaturedContentAndTracks must carry exactly
// one nested items[].tracks wrapper, and itemKind trackLockup must carry flat
// track items with no nested wrapper. Any other or mixed shape yields no items
// so the caller fails closed.
func shelfTrackItems(v map[string]interface{}) []interface{} {
	kind, _ := v["itemKind"].(string)
	items, _ := v["items"].([]interface{})
	if len(items) == 0 {
		return nil
	}

	switch kind {
	case "artistFeaturedContentAndTracks":
		if len(items) != 1 {
			return nil
		}
		obj, ok := items[0].(map[string]interface{})
		if !ok {
			return nil
		}
		tracks, ok := obj["tracks"].([]interface{})
		if !ok || len(tracks) == 0 {
			return nil
		}
		return tracks
	case "trackLockup":
		tracks := make([]interface{}, 0, len(items))
		for _, item := range items {
			obj, ok := item.(map[string]interface{})
			if !ok {
				return nil
			}
			if _, wrapped := obj["tracks"].([]interface{}); wrapped {
				return nil
			}
			tracks = append(tracks, obj)
		}
		return tracks
	default:
		return nil
	}
}

// serializedTrackTitle extracts a track title from a serialized track node.
func serializedTrackTitle(obj map[string]interface{}) string {
	for _, key := range []string{"title", "name", "songName", "trackName"} {
		if s, ok := obj[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// artistTopSongsSections returns every page section that holds an artist's top
// songs. Apple's artist-page markup is undocumented, so this is a best-effort
// narrowing: it matches a container labelled exactly "Top Songs" (aria-label)
// or a heading reading exactly "Top Songs". The caller requires exactly one
// match so unrelated sections (Albums, Music Videos, ...) that reuse the same
// row classes are never scanned.
func artistTopSongsSections(doc *goquery.Document) []*goquery.Selection {
	var sections []*goquery.Selection

	doc.Find("[aria-label]").Each(func(i int, s *goquery.Selection) {
		label, _ := s.Attr("aria-label")
		if isTopSongsLabel(label) {
			sections = append(sections, s)
		}
	})
	if len(sections) > 0 {
		return sections
	}

	doc.Find("h1, h2, h3").Each(func(i int, h *goquery.Selection) {
		if !isTopSongsLabel(h.Text()) {
			return
		}
		if container := h.Closest("section"); container.Length() > 0 {
			sections = append(sections, container)
		} else {
			sections = append(sections, h.Parent())
		}
	})

	return sections
}

// artistPageMatchesID reports whether the page identity (JSON-LD MusicGroup.url,
// canonical link, or og:url) is a trusted Apple Music artist URL for the
// requested artist id. Display names are never used. It fails closed on a
// missing, non-Apple, or conflicting identity.
func artistPageMatchesID(doc *goquery.Document, artistID string) bool {
	if artistID == "" {
		return false
	}

	var candidates []string
	doc.Find("script[type='application/ld+json']").Each(func(i int, s *goquery.Selection) {
		var data map[string]interface{}
		if err := json.Unmarshal([]byte(s.Text()), &data); err != nil {
			return
		}
		if typeVal, _ := data["@type"].(string); typeVal != "MusicGroup" && typeVal != "MusicArtist" {
			return
		}
		if u := getString(data, "url"); u != "" {
			candidates = append(candidates, u)
		}
	})
	if href, ok := doc.Find("link[rel='canonical']").Attr("href"); ok && href != "" {
		candidates = append(candidates, href)
	}
	if content, ok := doc.Find("meta[property='og:url']").Attr("content"); ok && content != "" {
		candidates = append(candidates, content)
	}

	matched := false
	for _, raw := range candidates {
		parsed, ok := trustedAppleURL(raw)
		if !ok {
			continue
		}
		id, isArtist := artistIDFromPath(parsed.Path)
		if !isArtist {
			continue
		}
		if id == artistID {
			matched = true
			continue
		}
		// A trusted Apple artist URL for a different artist is a conflict.
		return false
	}
	return matched
}

// artistIDFromPath returns the numeric artist id in an /artist/<slug>/<id>
// path.
func artistIDFromPath(path string) (string, bool) {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	for i := 0; i+2 < len(segments); i++ {
		if segments[i] == "artist" && appleNumericIDRegex.MatchString(segments[i+2]) {
			return segments[i+2], true
		}
	}
	return "", false
}

// extractArtistTopSongsFromHTML extracts an artist's top songs from page HTML
// (fallback method). It verifies the page is the requested artist's page and
// requires exactly one verified "Top Songs" section, so unrelated or another
// artist's sections that reuse the same row classes are never queued. It fails
// closed when the artist/page does not match, the section is absent or
// duplicated, or a row has no artist.
func extractArtistTopSongsFromHTML(doc *goquery.Document, artistID string) ([]TrackInfo, error) {
	if !artistPageMatchesID(doc, artistID) {
		return nil, errors.New("HTML page does not match the requested artist")
	}

	sections := artistTopSongsSections(doc)
	switch len(sections) {
	case 0:
		return nil, errors.New("no verified top songs section found in HTML")
	case 1:
	default:
		return nil, errors.New("multiple top songs sections found in HTML")
	}
	section := sections[0]

	tracks := []TrackInfo{}
	missingArtist := ""
	section.Find(".songs-list-row, .track-list-item").EachWithBreak(func(i int, s *goquery.Selection) bool {
		if len(tracks) >= 15 {
			return false
		}

		title := strings.TrimSpace(s.Find(".song-name, .track-title").Text())
		if title == "" {
			return true
		}

		rowArtist := strings.TrimSpace(s.Find(".by-line, .artist-name").Text())
		if rowArtist == "" {
			missingArtist = title
			return false
		}

		tracks = append(tracks, TrackInfo{
			Title:   title,
			Artists: []string{rowArtist},
		})
		return true
	})

	if missingArtist != "" {
		return nil, fmt.Errorf("cannot determine artist for top song %q", missingArtist)
	}
	if len(tracks) == 0 {
		return nil, errors.New("no artist top songs found in HTML")
	}

	return tracks, nil
}
