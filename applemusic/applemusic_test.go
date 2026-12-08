package applemusic

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"
)

type artistFixtureTransport struct {
	status        int
	body          string
	url           string
	location      string
	trackBodies   map[string]string
	trackStatus   int
	trackLocation string
}

func (tr *artistFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	status, body, location := tr.status, tr.body, tr.location
	if strings.Contains(req.URL.Path, "/artist/") {
		tr.url = req.URL.String()
	}
	if strings.Contains(req.URL.Path, "/album/") && tr.trackBodies != nil {
		if fixture, ok := tr.trackBodies[req.URL.Query().Get("i")]; ok {
			body = fixture
		}
	}
	if strings.Contains(req.URL.Path, "/album/") {
		if tr.trackStatus != 0 {
			status = tr.trackStatus
		}
		if tr.trackLocation != "" {
			location = tr.trackLocation
		}
	}
	header := make(http.Header)
	if location != "" {
		header.Set("Location", location)
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func trackPageFixture(title, artist string) string {
	return `<!doctype html><script type="application/ld+json">{"@type":"MusicComposition","name":"` + title + `","audio":{"@type":"MusicRecording","name":"` + title + `","byArtist":[{"@type":"MusicGroup","name":"` + artist + `"}]}}</script>`
}

func trackPageFixtureWithURL(title, artist, url string) string {
	return `<!doctype html><script type="application/ld+json">{"@type":"MusicComposition","name":"` + title + `","url":"` + url + `","audio":{"@type":"MusicRecording","name":"` + title + `","url":"` + url + `","byArtist":[{"@type":"MusicGroup","name":"` + artist + `"}]}}</script>`
}

type blockingTrackTransport struct {
	entered chan time.Time
}

func (tr *blockingTrackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	deadline, _ := req.Context().Deadline()
	tr.entered <- deadline
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func loadArtistFixture(t *testing.T, name string) *goquery.Document {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func serializedArtistDoc(t *testing.T, payload string) *goquery.Document {
	t.Helper()
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<script id="serialized-server-data" type="application/json">` + payload + `</script>`))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestExtractArtistTopSongsFromHTML(t *testing.T) {
	got, err := extractArtistTopSongsFromHTML(loadArtistFixture(t, "artist_top_songs_html.html"), "271256")
	if err != nil {
		t.Fatalf("extractArtistTopSongsFromHTML() error = %v", err)
	}
	want := []TrackInfo{
		{Title: "Teardrop", Artists: []string{"Massive Attack"}},
		{Title: "Angel", Artists: []string{"Massive Attack"}},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d tracks, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Title != want[i].Title || strings.Join(got[i].Artists, ",") != strings.Join(want[i].Artists, ",") {
			t.Errorf("track %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestExtractArtistTopSongsFromHTMLIgnoresOtherArtistSections(t *testing.T) {
	got, err := extractArtistTopSongsFromHTML(loadArtistFixture(t, "artist_top_songs_decoy_sections.html"), "271256")
	if err != nil {
		t.Fatalf("extractArtistTopSongsFromHTML() error = %v", err)
	}
	if len(got) != 1 || got[0].Title != "Actual Top Song" {
		t.Fatalf("extractArtistTopSongsFromHTML() = %+v, want only Top Songs section row", got)
	}
}

func TestExtractArtistTopSongsFromHTMLFailsClosedWithoutTopSongsLabel(t *testing.T) {
	got, err := extractArtistTopSongsFromHTML(loadArtistFixture(t, "artist_html_unlabeled_shelves.html"), "271256")
	if err == nil || got != nil {
		t.Fatalf("extractArtistTopSongsFromHTML() = (%v, %v), want nil tracks and error when no Top Songs section exists", got, err)
	}
}

func TestGetArtistTopSongsRequiresArtistID(t *testing.T) {
	if tracks, err := GetArtistTopSongs(context.Background(), "us", ""); err == nil || tracks != nil || err.Error() != "artistID is required" {
		t.Fatalf("GetArtistTopSongs() = (%v, %v), want nil tracks and artistID validation error", tracks, err)
	}
}

func TestExtractArtistTopSongRefsFromSerializedDataNestedLabeledShelf(t *testing.T) {
	got, err := extractArtistTopSongRefsFromSerializedData(loadArtistFixture(t, "artist_drake_top_songs_sanitized.html"), "271256")
	if err != nil {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() error = %v", err)
	}
	want := []serializedTrackRef{
		{Title: "WAIT FOR U (feat. Drake & Tems)", AlbumID: "1621119097", TrackID: "1621119447"},
		{Title: "Best I Ever Had", AlbumID: "1452017773", TrackID: "1452017954"},
		{Title: "Solar Eclipse", AlbumID: "6818209777", TrackID: "6818209989"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d refs, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("track ref %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	// Artist names are resolved from each song's own track page; the artist
	// page's Drake shelf must not be used as attribution for featured songs.
}

func TestExtractArtistTopSongRefsFromSerializedDataWeekndFlatShelf(t *testing.T) {
	got, err := extractArtistTopSongRefsFromSerializedData(loadArtistFixture(t, "artist_weeknd_flat_tracklockup_sanitized.html"), "479756766")
	if err != nil {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() error = %v", err)
	}
	want := []serializedTrackRef{
		{Title: "Wicked Games", AlbumID: "1714908584", TrackID: "1714908987"},
		{Title: "The Hills", AlbumID: "1440826239", TrackID: "1440826383"},
		{Title: "Cry For Me", AlbumID: "1793654348", TrackID: "1793654350"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("flat shelf refs = %+v, want %+v", got, want)
	}
	// The observed flat shelf has no per-track artist fields. Attribution is
	// intentionally obtained from each referenced track page instead.
}

func TestExtractArtistTopSongRefsFromSerializedDataTaylorNestedShelf(t *testing.T) {
	got, err := extractArtistTopSongRefsFromSerializedData(loadArtistFixture(t, "artist_taylor_swift_top_songs_sanitized.html"), "159260351")
	if err != nil {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() error = %v", err)
	}
	want := []serializedTrackRef{
		{Title: "Christmas Tree Farm", AlbumID: "1490369893", TrackID: "1490369895"},
		{Title: "The Fate of Ophelia", AlbumID: "1833328839", TrackID: "1833328840"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("nested shelf refs = %+v, want %+v", got, want)
	}
}

func TestExtractArtistTopSongRefsFromSerializedDataFailsClosedForWrongArtistAndDecoys(t *testing.T) {
	got, err := extractArtistTopSongRefsFromSerializedData(loadArtistFixture(t, "artist_shelf_decoys.html"), "271256")
	if err == nil || got != nil || err.Error() != "no verified top songs section found" {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() = (%v, %v), want no verified shelf for wrong artist and decoys", got, err)
	}
}

func TestExtractArtistTopSongRefsFromSerializedDataRejectsDuplicateTopSongsSections(t *testing.T) {
	got, err := extractArtistTopSongRefsFromSerializedData(loadArtistFixture(t, "artist_duplicate_top_songs_sections.html"), "271256")
	if err == nil || got != nil || err.Error() != "multiple top songs sections found" {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() = (%v, %v), want duplicate-section error", got, err)
	}
}

func TestIsTopSongsSectionIDRequiresArtistBoundMarker(t *testing.T) {
	for _, tc := range []struct {
		name, id, artistID string
		want               bool
	}{
		{"observed flat marker", "artists_479756766_default.marker.TopSongs-TrackLockupSection", "479756766", true},
		{"observed nested shelfgroup marker", "artists_159260351_default.marker.shelfgroup.FeaturedContent.TopSongs-ArtistFeaturedContentAndTracks", "159260351", true},
		{"exact nested path", "artists_271256_default.marker.shelfgroup.FeaturedContent.TopSongs-ArtistFeaturedContentAndTracks", "271256", true},
		{"Not.TopSongs path", "artists_271256_default.marker.Not.TopSongs-TrackLockupSection", "271256", false},
		{"wrong artist followed by requested id", "artists_999_default.marker.TopSongs-271256", "271256", false},
		{"reversed artist token", "271256_default.marker.TopSongs-artists_999", "271256", false},
		{"artist id in unrelated object id", "artists_999_default.marker.TopSongs-271256-track-1", "271256", false},
		{"requested artist but no TopSongs token", "artists_271256_default.marker.ArtistSingles", "271256", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTopSongsSectionID(tc.id, tc.artistID); got != tc.want {
				t.Fatalf("isTopSongsSectionID(%q, %s) = %v, want %v", tc.id, tc.artistID, got, tc.want)
			}
		})
	}
}

func TestExtractArtistTopSongRefsRejectsWrongKindAndMixedLayouts(t *testing.T) {
	tests := []struct {
		name, payload string
	}{
		{
			name:    "unsupported itemKind",
			payload: `[{"data":{"sections":[{"id":"artists_271256_default.marker.TopSongs-TrackLockupSection","itemKind":"albumLockup","items":[{"id":"1","title":"Not a song","contentDescriptor":{"url":"https://music.apple.com/us/album/a/10?i=1"}}]}]}}]`,
		},
		{
			name:    "nested and direct tracks mixed",
			payload: `[{"data":{"sections":[{"id":"artists_271256_default.marker.TopSongs-ArtistFeaturedContentAndTracks","itemKind":"artistFeaturedContentAndTracks","items":[{"tracks":[{"id":"1","title":"Nested Song","contentDescriptor":{"url":"https://music.apple.com/us/album/a/10?i=1"}}]},{"id":"2","title":"Direct Song","contentDescriptor":{"url":"https://music.apple.com/us/album/b/20?i=2"}}]}]}}]`,
		},
		{
			name:    "flat and nested tracks mixed",
			payload: `[{"data":{"sections":[{"id":"artists_271256_default.marker.TopSongs-TrackLockupSection","itemKind":"trackLockup","items":[{"id":"1","title":"Flat Song","contentDescriptor":{"url":"https://music.apple.com/us/album/a/10?i=1"}},{"id":"2","title":"Nested Wrapper","tracks":[{"id":"3","title":"Hidden Song","contentDescriptor":{"url":"https://music.apple.com/us/album/b/20?i=3"}}]}]}]}}]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := extractArtistTopSongRefsFromSerializedData(serializedArtistDoc(t, tc.payload), "271256")
			if err == nil || got != nil {
				t.Fatalf("extractArtistTopSongRefsFromSerializedData() = (%+v, %v), want fail-closed error", got, err)
			}
		})
	}
}

func TestExtractArtistTopSongRefsDeduplicatesRepeatedTrackIDs(t *testing.T) {
	payload := `[{"data":{"sections":[{"id":"artists_271256_default.marker.TopSongs-TrackLockupSection","itemKind":"trackLockup","items":[{"id":"1","title":"Same Song","contentDescriptor":{"url":"https://music.apple.com/us/album/a/10?i=1"}},{"id":"1","title":"Same Song","contentDescriptor":{"url":"https://music.apple.com/us/album/a/10?i=1"}},{"id":"2","title":"Other Song","contentDescriptor":{"url":"https://music.apple.com/us/album/b/20?i=2"}}]}]}}]`
	got, err := extractArtistTopSongRefsFromSerializedData(serializedArtistDoc(t, payload), "271256")
	if err != nil {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() error = %v", err)
	}
	want := []serializedTrackRef{{Title: "Same Song", AlbumID: "10", TrackID: "1"}, {Title: "Other Song", AlbumID: "20", TrackID: "2"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("refs = %+v, want repeated ID deduplicated to %+v", got, want)
	}
}

func TestExtractArtistTopSongRefsRejectsConflictingMetadataForRepeatedTrackID(t *testing.T) {
	payload := `[{"data":{"sections":[{"id":"artists_271256_default.marker.TopSongs-TrackLockupSection","itemKind":"trackLockup","items":[{"id":"1","title":"First Title","contentDescriptor":{"url":"https://music.apple.com/us/album/a/10?i=1"}},{"id":"1","title":"Different Title","contentDescriptor":{"url":"https://music.apple.com/us/album/a/10?i=1"}}]}]}}]`
	got, err := extractArtistTopSongRefsFromSerializedData(serializedArtistDoc(t, payload), "271256")
	if err == nil || got != nil || !strings.Contains(err.Error(), "conflicting metadata") {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() = (%+v, %v), want conflicting metadata error", got, err)
	}
}

func TestExtractArtistTopSongRefsRejectsConflictingAlbumForRepeatedTrackID(t *testing.T) {
	payload := `[{"data":{"sections":[{"id":"artists_271256_default.marker.TopSongs-TrackLockupSection","itemKind":"trackLockup","items":[{"id":"1","title":"Same Song","contentDescriptor":{"url":"https://music.apple.com/us/album/a/10?i=1"}},{"id":"1","title":"Same Song","contentDescriptor":{"url":"https://music.apple.com/us/album/b/20?i=1"}}]}]}}]`
	got, err := extractArtistTopSongRefsFromSerializedData(serializedArtistDoc(t, payload), "271256")
	if err == nil || got != nil || !strings.Contains(err.Error(), "conflicting metadata for top song id") {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() = (%+v, %v), want album conflict error for repeated track ID", got, err)
	}
}

func TestScrapeArtistTopSongsDoesNotFallbackForMalformedSerializedData(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "artist_html_malformed_blob_fallback.html"))
	if err != nil {
		t.Fatal(err)
	}
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{status: http.StatusOK, body: string(data)}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := scrapeArtistTopSongs(context.Background(), "us", "271256")
	if err == nil || got != nil || !strings.Contains(err.Error(), "failed to parse serialized-server-data") {
		t.Fatalf("scrapeArtistTopSongs() = (%+v, %v), want malformed serialized data to fail closed despite HTML decoy", got, err)
	}
}

func TestExtractArtistTopSongsFromHTMLRejectsWrongOrMissingRequestedArtistIdentity(t *testing.T) {
	for _, fixture := range []string{"artist_html_mismatched_identity.html", "artist_html_missing_identity.html"} {
		t.Run(fixture, func(t *testing.T) {
			got, err := extractArtistTopSongsFromHTML(loadArtistFixture(t, fixture), "271256")
			if err == nil || got != nil || !strings.Contains(err.Error(), "requested artist") {
				t.Fatalf("extractArtistTopSongsFromHTML() = (%+v, %v), want requested-artist identity error", got, err)
			}
		})
	}
}

func TestExtractArtistTopSongsFromHTMLRejectsMultipleTopSongsSections(t *testing.T) {
	got, err := extractArtistTopSongsFromHTML(loadArtistFixture(t, "artist_html_multiple_top_songs_sections.html"), "271256")
	if err == nil || got != nil || err.Error() != "multiple top songs sections found in HTML" {
		t.Fatalf("extractArtistTopSongsFromHTML() = (%+v, %v), want duplicate HTML section error", got, err)
	}
}

func TestScrapeArtistTopSongsDoesNotFallbackForAmbiguousSerializedShelves(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "artist_duplicate_top_songs_html_decoy.html"))
	if err != nil {
		t.Fatal(err)
	}
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{status: http.StatusOK, body: string(data)}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := scrapeArtistTopSongs(context.Background(), "us", "271256")
	if err == nil || got != nil || !strings.Contains(err.Error(), "multiple top songs sections found") {
		t.Fatalf("scrapeArtistTopSongs() = (%+v, %v), want ambiguous serialized shelf error despite HTML decoy", got, err)
	}
}

func TestExtractArtistTopSongRefsFromSerializedDataRejectsNegatedLabelFixture(t *testing.T) {
	got, err := extractArtistTopSongRefsFromSerializedData(loadArtistFixture(t, "artist_not_top_songs_label.html"), "271256")
	if err == nil || got != nil || err.Error() != "no verified top songs section found" {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() = (%v, %v), want fail-closed result for Not Top Songs fixture", got, err)
	}
}

func TestExtractArtistTopSongsHTMLRejectsNegatedTopSongsLabel(t *testing.T) {
	got, err := extractArtistTopSongsFromHTML(loadArtistFixture(t, "artist_not_top_songs_label.html"), "271256")
	if err == nil || got != nil {
		t.Fatalf("extractArtistTopSongsFromHTML() = (%v, %v), want fail-closed result for Not Top Songs label", got, err)
	}
}

func TestGetArtistTopSongsValidatesCountryAndNumericArtistID(t *testing.T) {
	for _, tc := range []struct{ country, id, wantError string }{
		{"usa", "123", "invalid country code"},
		{"us", "abc", "invalid artist ID"},
	} {
		t.Run(tc.wantError, func(t *testing.T) {
			if tracks, err := GetArtistTopSongs(context.Background(), tc.country, tc.id); err == nil || tracks != nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("GetArtistTopSongs() = (%v, %v), want %q", tracks, err, tc.wantError)
			}
		})
	}
}

func TestResolveArtistTopSongArtistsUsesTrackMetadataNotArtistPageAttribution(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{
		status: http.StatusOK,
		body:   trackPageFixtureWithURL("WAIT FOR U (feat. Drake & Tems)", "Future", "https://music.apple.com/us/song/wait-for-u-feat-drake-tems/1621119447"),
	}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := resolveArtistTopSongArtists(context.Background(), "us", []serializedTrackRef{{
		Title: "WAIT FOR U (feat. Drake & Tems)", AlbumID: "1621119097", TrackID: "1621119447",
	}})
	if err != nil {
		t.Fatalf("resolveArtistTopSongArtists() error = %v", err)
	}
	if len(got) != 1 || len(got[0].Artists) != 1 || got[0].Artists[0] != "Future" {
		t.Fatalf("resolved track = %+v, want primary artist Future from its own metadata", got)
	}
}

func TestResolveArtistTopSongArtistsFailsClosedWhenTrackReferenceIsIncomplete(t *testing.T) {
	got, err := resolveArtistTopSongArtists(context.Background(), "us", []serializedTrackRef{{Title: "Unknown track", TrackID: "123"}})
	if err == nil || got != nil || !strings.Contains(err.Error(), `cannot determine artist for top song "Unknown track"`) {
		t.Fatalf("resolveArtistTopSongArtists() = (%v, %v), want attribution error", got, err)
	}
}

func TestResolveArtistTopSongArtistsPropagatesTrackLookupFailure(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{status: http.StatusNotFound}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := resolveArtistTopSongArtists(context.Background(), "us", []serializedTrackRef{{
		Title: "Unavailable song", AlbumID: "123", TrackID: "456",
	}})
	if err == nil || got != nil || !strings.Contains(err.Error(), `cannot determine artist for top song "Unavailable song"`) {
		t.Fatalf("resolveArtistTopSongArtists() = (%v, %v), want clear track artist lookup error", got, err)
	}
}

func TestResolveArtistTopSongArtistsFailsClosedWithoutFetchedTrackIdentity(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{
		status: http.StatusOK,
		body:   trackPageFixture("Exact title but no URL", "Artist"),
	}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := resolveArtistTopSongArtists(context.Background(), "us", []serializedTrackRef{{
		Title: "Exact title but no URL", AlbumID: "123", TrackID: "456",
	}})
	if err == nil || got != nil {
		t.Fatalf("resolveArtistTopSongArtists() = (%v, %v), want fail-closed result without recording identity", got, err)
	}
}

func TestExtractTrackFromJSONLDFailsClosedWithoutRecordingURL(t *testing.T) {
	doc := loadArtistFixture(t, "composition_url_without_recording_url.html")
	got, err := extractTrackFromJSONLD(doc, "1621119447")
	if err == nil || got != nil || !strings.Contains(err.Error(), "no JSON-LD recording matched") {
		t.Fatalf("extractTrackFromJSONLD() = (%+v, %v), want fail-closed result when only composition URL identifies track", got, err)
	}
}

func TestTrackIDFromURLValidatesHostSchemeAndNumericIdentity(t *testing.T) {
	for _, tc := range []struct{ name, rawURL, want string }{
		{"direct song URL", "https://music.apple.com/us/song/gods-plan/1418213269", "1418213269"},
		{"legacy album query URL", "https://itunes.apple.com/us/album/gods-plan/1418213110?i=1418213269", "1418213269"},
		{"Apple subdomain", "https://amp-api.music.apple.com/us/song/gods-plan/1418213269", "1418213269"},
		{"http scheme", "http://music.apple.com/us/song/gods-plan/1418213269", ""},
		{"non-Apple host", "https://example.net/us/song/gods-plan/1418213269", ""},
		{"lookalike host", "https://music.apple.com.attacker.example/us/song/gods-plan/1418213269", ""},
		{"relative URL", "/us/song/gods-plan/1418213269", ""},
		{"nonnumeric song id", "https://music.apple.com/us/song/gods-plan/not-a-number", ""},
		{"nonnumeric legacy query id", "https://music.apple.com/us/album/gods-plan/1418213110?i=not-a-number", ""},
		{"conflicting direct and query ids", "https://music.apple.com/us/song/gods-plan/1418213269?i=999", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := trackIDFromURL(tc.rawURL); got != tc.want {
				t.Errorf("trackIDFromURL(%q) = %q, want %q", tc.rawURL, got, tc.want)
			}
		})
	}
}

func TestExtractTrackFromJSONLDSupportsLegacyMusicRecordingURL(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<script type="application/ld+json">{"@type":"MusicRecording","name":"God's Plan","url":"https://music.apple.com/us/album/gods-plan/1418213110?i=1418213269","byArtist":{"@type":"MusicGroup","name":"Drake"}}</script>`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := extractTrackFromJSONLD(doc, "1418213269")
	if err != nil {
		t.Fatalf("extractTrackFromJSONLD() error = %v", err)
	}
	if got.Title != "God's Plan" || got.URL != "https://music.apple.com/us/album/gods-plan/1418213110?i=1418213269" || len(got.Artists) != 1 || got.Artists[0] != "Drake" {
		t.Fatalf("extractTrackFromJSONLD() = %+v, want legacy MusicRecording URL and Drake", got)
	}
}

func TestGetTrackSupportsNestedDirectSongRecordingURL(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "track_wait_for_u_direct_public.html"))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &artistFixtureTransport{status: http.StatusOK, body: string(data)}}
	got, err := getTrackWithClient(context.Background(), client, "us", "1621119097", "1621119447")
	if err != nil {
		t.Fatalf("getTrackWithClient() error = %v", err)
	}
	if got.Title != "WAIT FOR U (feat. Drake & Tems)" || got.URL != "https://music.apple.com/us/song/wait-for-u-feat-drake-tems/1621119447" || len(got.Artists) != 1 || got.Artists[0] != "Future" {
		t.Fatalf("getTrackWithClient() = %+v, want public direct-song identity and Future attribution", got)
	}
}

func TestGetTrackSupportsGBLegacyAlbumURLAndJPDirectRecordingIdentity(t *testing.T) {
	gbData, err := os.ReadFile(filepath.Join("testdata", "track_gods_plan_gb_legacy_public.html"))
	if err != nil {
		t.Fatal(err)
	}
	gbClient := &http.Client{Transport: &artistFixtureTransport{status: http.StatusOK, body: string(gbData)}}
	gbTrack, err := getTrackWithClient(context.Background(), gbClient, "gb", "1418213110", "1418213269")
	if err != nil {
		t.Fatalf("GB legacy getTrackWithClient() error = %v", err)
	}
	if gbTrack.Title != "God's Plan" || gbTrack.URL != "https://music.apple.com/gb/song/gods-plan/1418213269" || len(gbTrack.Artists) != 1 || gbTrack.Artists[0] != "Drake" {
		t.Fatalf("GB legacy track = %+v, want Drake metadata with matching GB song ID", gbTrack)
	}

	jpDoc := loadArtistFixture(t, "track_gods_plan_jp_public.html")
	jpTrack, err := extractTrackFromJSONLD(jpDoc, "1418213269")
	if err != nil {
		t.Fatalf("JP direct-song extractTrackFromJSONLD() error = %v", err)
	}
	if jpTrack.Title != "ゴッズ・プラン" || jpTrack.URL != "https://music.apple.com/jp/song/%E3%82%B4%E3%83%83%E3%82%BA-%E3%83%97%E3%83%A9%E3%83%B3/1418213269" || len(jpTrack.Artists) != 1 || jpTrack.Artists[0] != "ドレイク" {
		t.Fatalf("JP track = %+v, want localized title/artist and stable numeric ID", jpTrack)
	}
}

func TestGetTrackFailsClosedOnPublicHTTP200WithoutJSONLDIdentity(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "track_missing_id_no_jsonld_public.html"))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &artistFixtureTransport{status: http.StatusOK, body: string(data)}}
	got, err := getTrackWithClient(context.Background(), client, "us", "1621119097", "999999999999")
	if err == nil || got != nil {
		t.Fatalf("getTrackWithClient() = (%+v, %v), want fail-closed result for HTTP 200 page without track JSON-LD", got, err)
	}
}

func TestResolveArtistTopSongArtistsRejectsMismatchedFetchedTrackID(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{
		status: http.StatusOK,
		body:   trackPageFixtureWithURL("Expected title", "Artist", "https://music.apple.com/us/song/expected-title/999"),
	}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := resolveArtistTopSongArtists(context.Background(), "us", []serializedTrackRef{{Title: "Expected title", AlbumID: "123", TrackID: "456"}})
	if err == nil || got != nil {
		t.Fatalf("resolveArtistTopSongArtists() = (%v, %v), want fail-closed result for mismatched recording identity", got, err)
	}
}

func TestResolveArtistTopSongArtistsSelectsOrRejectsSameTitleWrongFirstRecording(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "track_same_title_multiple_recordings.html"))
	if err != nil {
		t.Fatal(err)
	}
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{status: http.StatusOK, body: string(data)}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := resolveArtistTopSongArtists(context.Background(), "us", []serializedTrackRef{{
		Title: "WAIT FOR U (feat. Drake & Tems)", AlbumID: "1621119097", TrackID: "1621119447",
	}})
	if err != nil {
		if strings.Contains(err.Error(), "did not match the resolved track") || strings.Contains(err.Error(), "cannot verify track identity") {
			return // safe fail-closed behavior when the parser chooses the wrong duplicate
		}
		t.Fatalf("resolveArtistTopSongArtists() error = %v, want safe mismatch rejection or correct recording", err)
	}
	if len(got) != 1 || len(got[0].Artists) != 1 || got[0].Artists[0] != "Future" {
		t.Fatalf("resolveArtistTopSongArtists() = %+v, want requested recording's Future attribution", got)
	}
}

func TestSerializedTrackRefRejectsConflictingTrackIDs(t *testing.T) {
	ref, err := serializedTrackRefFrom(map[string]interface{}{
		"title": "Conflicting Song",
		"id":    "456",
		"contentDescriptor": map[string]interface{}{
			"url": "https://music.apple.com/us/album/album/123?i=789",
		},
	})
	if err == nil || ref != (serializedTrackRef{}) || !strings.Contains(err.Error(), "conflicting track id") {
		t.Fatalf("serializedTrackRefFrom() = (%+v, %v), want reject conflicting id and ?i=", ref, err)
	}
}

func TestResolveArtistTopSongArtistsRejectsTrackPageRedirect(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{
		status:        http.StatusOK,
		trackStatus:   http.StatusFound,
		trackLocation: "https://example.net/track-metadata",
	}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := resolveArtistTopSongArtists(context.Background(), "us", []serializedTrackRef{{Title: "Redirect Song", AlbumID: "123", TrackID: "456"}})
	if err == nil || got != nil || !strings.Contains(err.Error(), "non-Apple host") {
		t.Fatalf("resolveArtistTopSongArtists() = (%v, %v), want non-Apple track redirect refusal", got, err)
	}
}

func TestResolveArtistTopSongArtistsEnforcesTrackPageBodyLimit(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{
		status:      http.StatusOK,
		trackBodies: map[string]string{"456": strings.Repeat("x", maxTrackPageBytes+1)},
	}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := resolveArtistTopSongArtists(context.Background(), "us", []serializedTrackRef{{Title: "Large Song Page", AlbumID: "123", TrackID: "456"}})
	if err == nil || got != nil || !strings.Contains(err.Error(), "track page exceeds") {
		t.Fatalf("resolveArtistTopSongArtists() = (%v, %v), want track page size error", got, err)
	}
}

func TestResolveArtistTopSongArtistsRejectsMissingTrackMetadata(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{status: http.StatusOK, body: "<html><body>empty page</body></html>"}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := resolveArtistTopSongArtists(context.Background(), "us", []serializedTrackRef{{Title: "Missing Metadata", AlbumID: "123", TrackID: "456"}})
	if err == nil || got != nil || !strings.Contains(err.Error(), `cannot determine artist for top song "Missing Metadata"`) {
		t.Fatalf("resolveArtistTopSongArtists() = (%v, %v), want missing metadata error", got, err)
	}
}

func TestResolveArtistTopSongArtistsUsesTotalDeadlineAndCancellation(t *testing.T) {
	oldClient := artistHTTPClient
	transport := &blockingTrackTransport{entered: make(chan time.Time, 1)}
	artistHTTPClient = &http.Client{Transport: transport, CheckRedirect: appleRedirectPolicy}
	defer func() { artistHTTPClient = oldClient }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := resolveArtistTopSongArtists(ctx, "us", []serializedTrackRef{{Title: "Slow Song", AlbumID: "123", TrackID: "456"}})
		result <- err
	}()

	select {
	case deadline := <-transport.entered:
		if deadline.IsZero() || !deadline.After(time.Now()) || time.Until(deadline) > artistResolutionTimeout {
			t.Fatalf("track lookup deadline = %v, want bounded by %v", deadline, artistResolutionTimeout)
		}
	case <-time.After(time.Second):
		t.Fatal("track lookup did not start")
	}
	cancel()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "cannot determine artist for top song") {
			t.Fatalf("resolution after cancellation = %v, want cancellation error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("track lookup did not stop after context cancellation")
	}
}

func TestExtractArtistTopSongsRejectsUnrecognizedMarkup(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<html><body><p>Artist page without tracks</p></body></html>"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := extractArtistTopSongRefsFromSerializedData(doc, "123"); err == nil || got != nil {
		t.Fatalf("extractArtistTopSongRefsFromSerializedData() = (%v, %v), want error and nil refs", got, err)
	}
	if got, err := extractArtistTopSongsFromHTML(doc, "123"); err == nil || got != nil {
		t.Fatalf("extractArtistTopSongsFromHTML() = (%v, %v), want error and nil tracks", got, err)
	}
}

func TestScrapeArtistTopSongsUsesCountryAndExtractsFixture(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "artist_drake_top_songs_sanitized.html"))
	if err != nil {
		t.Fatal(err)
	}
	transport := &artistFixtureTransport{status: http.StatusOK, body: string(data), trackBodies: map[string]string{
		"1621119447": trackPageFixtureWithURL("WAIT FOR U (feat. Drake & Tems)", "Future", "https://music.apple.com/us/song/wait-for-u-feat-drake-tems/1621119447"),
		"1452017954": trackPageFixtureWithURL("Best I Ever Had", "Drake", "https://music.apple.com/us/song/best-i-ever-had/1452017954"),
		"6818209989": trackPageFixtureWithURL("Solar Eclipse", "Drake", "https://music.apple.com/us/song/solar-eclipse/6818209989"),
	}}
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: transport, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	got, err := scrapeArtistTopSongs(context.Background(), "gb", "271256")
	if err != nil {
		t.Fatalf("scrapeArtistTopSongs() error = %v", err)
	}
	if !strings.Contains(transport.url, "/gb/artist/271256") {
		t.Fatalf("requested URL = %q, want gb artist URL", transport.url)
	}
	if got == nil || got.Artist != "Drake" || len(got.Tracks) != 3 || got.Tracks[0].Title != "WAIT FOR U (feat. Drake & Tems)" || len(got.Tracks[0].Artists) != 1 || got.Tracks[0].Artists[0] != "Future" {
		t.Fatalf("scrapeArtistTopSongs() = %+v, want Drake page artist and Future track attribution", got)
	}
}

func TestScrapeArtistTopSongsReturnsHTTPStatusError(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{status: http.StatusNotFound}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	if tracks, err := scrapeArtistTopSongs(context.Background(), "us", "missing"); err == nil || tracks != nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("scrapeArtistTopSongs() = (%v, %v), want HTTP 404 error and nil tracks", tracks, err)
	}
}

func TestScrapeArtistTopSongsRejectsNonAppleRedirect(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{
		status:   http.StatusFound,
		location: "https://example.net/redirected-page",
	}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	if tracks, err := scrapeArtistTopSongs(context.Background(), "us", "123"); err == nil || tracks != nil || !strings.Contains(err.Error(), "non-Apple host") {
		t.Fatalf("scrapeArtistTopSongs() = (%v, %v), want non-Apple redirect refusal", tracks, err)
	}
}

func TestScrapeArtistTopSongsEnforcesBodyLimit(t *testing.T) {
	oldClient := artistHTTPClient
	artistHTTPClient = &http.Client{Transport: &artistFixtureTransport{
		status: http.StatusOK,
		body:   strings.Repeat("x", maxArtistPageBytes+1),
	}, CheckRedirect: appleRedirectPolicy}
	t.Cleanup(func() { artistHTTPClient = oldClient })

	if tracks, err := scrapeArtistTopSongs(context.Background(), "us", "123"); err == nil || tracks != nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("scrapeArtistTopSongs() = (%v, %v), want body-size error", tracks, err)
	}
}

func TestAppleRedirectPolicyEnforcesHTTPSAppleHostAndHopLimit(t *testing.T) {
	for _, rawURL := range []string{"http://music.apple.com/us/artist/1", "https://example.net/us/artist/1"} {
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := appleRedirectPolicy(req, nil); err == nil {
			t.Errorf("appleRedirectPolicy(%q) unexpectedly allowed redirect", rawURL)
		}
	}
	req, err := http.NewRequest(http.MethodGet, "https://music.apple.com/us/artist/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	via := make([]*http.Request, 5)
	for i := range via {
		via[i] = req
	}
	if err := appleRedirectPolicy(req, via); err == nil || !strings.Contains(err.Error(), "5 redirects") {
		t.Fatalf("appleRedirectPolicy() after five hops = %v, want hop-limit error", err)
	}
}

func TestParseAppleMusicURL(t *testing.T) {
	tests := []struct {
		name    string
		url     string
		want    AppleMusicRequest
		wantErr bool
	}{
		{
			name: "artist url",
			url:  "https://music.apple.com/us/artist/the-beatles/136975",
			want: AppleMusicRequest{Country: "us", ArtistID: "136975"},
		},
		{
			name: "artist url gb",
			url:  "https://music.apple.com/gb/artist/the-beatles/136975",
			want: AppleMusicRequest{Country: "gb", ArtistID: "136975"},
		},
		{
			name: "album us",
			url:  "https://music.apple.com/us/album/the-dark-side-of-the-moon/1441165866",
			want: AppleMusicRequest{Country: "us", AlbumID: "1441165866"},
		},
		{
			name: "playlist pl prefix",
			url:  "https://music.apple.com/us/playlist/90s-alternative/pl.u-8VoLGjY1l8l5l5l5l5",
			want: AppleMusicRequest{Country: "us", PlaylistID: "pl.u-8VoLGjY1l8l5l5l5l5"},
		},
		{
			name: "track with i query",
			url:  "https://music.apple.com/us/album/album-name/123456789?i=1646389445",
			want: AppleMusicRequest{Country: "us", AlbumID: "123456789", TrackID: "1646389445"},
		},
		{
			name: "itunes domain",
			url:  "https://itunes.apple.com/us/album/album-name/123456789",
			want: AppleMusicRequest{Country: "us", AlbumID: "123456789"},
		},
		{
			name: "itunes track URL with album context",
			url:  "https://itunes.apple.com/gb/album/album-name/123456789?i=987654321",
			want: AppleMusicRequest{Country: "gb", AlbumID: "123456789", TrackID: "987654321"},
		},
		{
			name: "uk country",
			url:  "https://music.apple.com/gb/album/album-name/123456789",
			want: AppleMusicRequest{Country: "gb", AlbumID: "123456789"},
		},
		{
			name:    "invalid no apple.com",
			url:     "https://example.com/album/id123",
			want:    AppleMusicRequest{},
			wantErr: true,
		},
		{
			name:    "lookalike apple host",
			url:     "https://music.apple.com.attacker.example/us/artist/drake/271256",
			wantErr: true,
		},
		{
			name:    "non-https Apple URL",
			url:     "http://music.apple.com/us/artist/drake/271256",
			wantErr: true,
		},
		{
			name:    "no id",
			url:     "https://music.apple.com/us/album/no-id-here",
			want:    AppleMusicRequest{Country: "us"},
			wantErr: true, // no ID extracted
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseAppleMusicURL(tt.url)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseAppleMusicURL() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}
			if got != tt.want {
				t.Errorf("ParseAppleMusicURL() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
