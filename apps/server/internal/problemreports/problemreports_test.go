package problemreports

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

type redactionCase struct {
	Name        string   `json:"name"`
	Input       string   `json:"input"`
	ServerHosts []string `json:"serverHosts"`
	Expected    string   `json:"expected"`
	Redactions  int      `json:"redactions"`
}

func loadRedactionCases(t *testing.T) []redactionCase {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "api", "fixtures", "problem-report-redaction-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []redactionCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) < 20 {
		t.Fatalf("only %d redaction cases were read", len(fixture.Cases))
	}
	return fixture.Cases
}

// The shared leak corpus: Web and the native clients run the same cases.
func TestRedactionMatchesTheSharedFixtureCorpus(t *testing.T) {
	for _, item := range loadRedactionCases(t) {
		t.Run(item.Name, func(t *testing.T) {
			got, count := RedactWithServerHosts(item.Input, item.ServerHosts)
			if got != item.Expected {
				t.Errorf("Redact(%q)\n got %q\nwant %q", item.Input, got, item.Expected)
			}
			if count != item.Redactions {
				t.Errorf("Redact(%q) replaced %d values, want %d", item.Input, count, item.Redactions)
			}
			again, more := RedactWithServerHosts(got, item.ServerHosts)
			if again != got || more != 0 {
				t.Errorf("redacting the output again changed it: %q (%d)", again, more)
			}
		})
	}
}

// Every kind of secret the design names is gone from the output, whatever
// surrounds it.
func TestRedactionStripsEverySecretKind(t *testing.T) {
	secrets := map[string]string{
		"token":    "Authorization: Bearer s3cr3tT0kenValue99",
		"jwt":      "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.Zm9vYmFyYmF6",
		"cookie":   "Cookie: velvet.sid=c00kieValue",
		"userinfo": "https://alice:hunter2@host.example.com/x",
		"query":    "/api/v1/x?token=q1q2q3",
		"pin":      "pin 987654",
		"email":    "someone@example.org",
		"host":     "nas.lan",
		"ipv4":     "203.0.113.9",
		"ipv6":     "2001:db8:85a3:0:0:8a2e:370:7334",
	}
	forbidden := []string{"s3cr3tT0kenValue99", "eyJhbGciOiJIUzI1NiJ9", "c00kieValue", "hunter2", "alice",
		"host.example.com", "q1q2q3", "987654", "someone@example.org", "nas.lan", "203.0.113.9", "2001:db8"}
	for name, secret := range secrets {
		got, count := Redact("before " + secret + " after")
		if count == 0 {
			t.Errorf("%s: nothing was redacted in %q", name, got)
		}
		for _, value := range forbidden {
			if strings.Contains(got, value) {
				t.Errorf("%s: %q still contains %q", name, got, value)
			}
		}
	}
}

func TestSanitizeDescriptionBoundsAndRedacts(t *testing.T) {
	text, count, err := SanitizeDescription("  It froze on https://velvet.example.com/scenes/1?t=5  ", nil)
	if err != nil || text != "It froze on https://[host]/scenes/1" || count != 1 {
		t.Errorf("SanitizeDescription = %q, %d, %v", text, count, err)
	}
	if _, _, err := SanitizeDescription(strings.Repeat("é", MaxDescriptionRunes+1), nil); !errors.Is(err, ErrInvalidPart) {
		t.Errorf("long description err = %v", err)
	}
	if _, _, err := SanitizeDescription(strings.Repeat("é", MaxDescriptionRunes), nil); err != nil {
		t.Errorf("2,000 characters are allowed: %v", err)
	}
}

// pngWithText encodes a PNG and splices a tEXt chunk after IHDR, as an
// editor writing metadata would.
func pngWithText(t *testing.T, width, height int, keyword, value string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 90, 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	payload := append([]byte(keyword+"\x00"), value...)
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(len(payload)))
	chunk.WriteString("tEXt")
	chunk.Write(payload)
	_ = binary.Write(&chunk, binary.BigEndian, crc32.ChecksumIEEE(append([]byte("tEXt"), payload...)))
	ihdrEnd := 8 + 8 + 13 + 4
	return append(append(append([]byte{}, data[:ihdrEnd]...), chunk.Bytes()...), data[ihdrEnd:]...)
}

func jpegWithEXIF(t *testing.T, width, height int, marker string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, nil); err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	payload := append([]byte("Exif\x00\x00"), marker...)
	segment := []byte{0xFF, 0xE1, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}
	segment = append(segment, payload...)
	return append(append(append([]byte{}, data[:2]...), segment...), data[2:]...)
}

func TestReencodeScreenshotStripsMetadata(t *testing.T) {
	withText := pngWithText(t, 64, 48, "Comment", "GPS 51.5,-0.12 owner jane")
	if !bytes.Contains(withText, []byte("owner jane")) {
		t.Fatal("fixture lacks its metadata")
	}
	shot, err := ReencodeScreenshot(context.Background(), withText)
	if err != nil {
		t.Fatal(err)
	}
	if shot.ContentType != "image/png" || bytes.Contains(shot.Content, []byte("owner jane")) ||
		bytes.Contains(shot.Content, []byte("tEXt")) {
		t.Errorf("PNG metadata survived: type %s", shot.ContentType)
	}
	withEXIF := jpegWithEXIF(t, 32, 32, "SerialNumber=XYZ123")
	shot, err = ReencodeScreenshot(context.Background(), withEXIF)
	if err != nil {
		t.Fatal(err)
	}
	if shot.ContentType != "image/jpeg" || bytes.Contains(shot.Content, []byte("XYZ123")) ||
		bytes.Contains(shot.Content, []byte("Exif")) {
		t.Errorf("JPEG EXIF survived")
	}
}

func TestReencodeScreenshotCapsTheLongEdge(t *testing.T) {
	shot, err := ReencodeScreenshot(context.Background(), pngWithText(t, 3000, 1500, "a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	if shot.Width != MaxScreenshotLongEdge || shot.Height != 1280 {
		t.Errorf("scaled to %dx%d", shot.Width, shot.Height)
	}
	decoded, _, err := image.DecodeConfig(bytes.NewReader(shot.Content))
	if err != nil || decoded.Width != MaxScreenshotLongEdge {
		t.Errorf("stored image is %dx%d (%v)", decoded.Width, decoded.Height, err)
	}
}

func TestReencodeScreenshotRefusesOtherFormatsAndHugeCanvases(t *testing.T) {
	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	if _, err := ReencodeScreenshot(context.Background(), gif); !errors.Is(err, ErrInvalidScreenshot) {
		t.Errorf("GIF err = %v", err)
	}
	// A valid header claiming 100000x100000 pixels.
	huge := pngWithText(t, 1, 1, "a", "b")
	binary.BigEndian.PutUint32(huge[16:20], 100000)
	binary.BigEndian.PutUint32(huge[20:24], 100000)
	if _, err := ReencodeScreenshot(context.Background(), huge); !errors.Is(err, ErrInvalidScreenshot) {
		t.Errorf("huge canvas err = %v", err)
	}
	if _, err := ReencodeScreenshot(context.Background(), bytes.Repeat([]byte{1}, MaxScreenshotUploadBytes+1)); !errors.Is(err, ErrInvalidScreenshot) {
		t.Errorf("oversized upload err = %v", err)
	}
}

func TestReferenceCodesRoundTripAndFoldLookAlikes(t *testing.T) {
	code, err := NewReferenceCode()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 13 || !strings.HasPrefix(code, "VLV-") || code[8] != '-' {
		t.Fatalf("code = %q", code)
	}
	if parsed, err := ParseReferenceCode(strings.ToLower(code)); err != nil || parsed != code {
		t.Errorf("parse lower = %q, %v", parsed, err)
	}
	if parsed, err := ParseReferenceCode("vlv 7k2m 9qxo"); err != nil || parsed != "VLV-7K2M-9QX0" {
		t.Errorf("parse folded = %q, %v", parsed, err)
	}
	for _, bad := range []string{"", "VLV-7K2M", "VLV-7K2M-9QXU", "VLV-7K2M-9QXD-1"} {
		if _, err := ParseReferenceCode(bad); err == nil {
			t.Errorf("ParseReferenceCode(%q) accepted", bad)
		}
	}
}

func TestErrorRingMatchesOnlyTheOwner(t *testing.T) {
	ring := NewErrorRing()
	now := time.Now()
	ring.Record(ServerError{RequestID: "old-mine", Status: 500, At: now.Add(-time.Hour), OwnerDigest: "me"})
	ring.Record(ServerError{RequestID: "recent-mine", Status: 404, At: now.Add(-time.Minute), OwnerDigest: "me"})
	ring.Record(ServerError{RequestID: "theirs", Status: 500, At: now, OwnerDigest: "them"})
	got := ring.Matching("me", now.Add(-15*time.Minute), []string{"old-mine", "theirs"})
	if len(got) != 2 || got[0].RequestID != "recent-mine" || got[1].RequestID != "old-mine" {
		t.Fatalf("matched %+v", got)
	}
	for range ErrorRingCapacity {
		ring.Record(ServerError{RequestID: "filler", At: now, OwnerDigest: "them"})
	}
	if got := ring.Matching("me", time.Time{}, nil); len(got) != 0 {
		t.Errorf("the ring kept %d entries past its capacity", len(got))
	}
	var nilRing *ErrorRing
	nilRing.Record(ServerError{})
	if nilRing.Matching("me", time.Time{}, nil) != nil {
		t.Error("a nil ring matched")
	}
}

func TestBundleHoldsTheChosenSectionsAndAReadme(t *testing.T) {
	var output bytes.Buffer
	report := BundleReport{ReferenceCode: "VLV-7K2M-9QXD", CreatedAt: time.Unix(1_800_000_000, 0),
		Platform: "web", AppVersion: "1.0", Description: "It froze", ServerRedactions: 2,
		Parts: map[string][]byte{PartDevice: []byte(`{"platform":"web"}`), PartScreenshot: {0xFF, 0xD8},
			PartLogs:   []byte(`{"entries":[{"time":"2026-11-19T10:00:00Z","level":"error","source":"api","event":"api.request_failed","fields":{"status":500,"route":"GET /api/v1/scenes/{sceneId}"}}]}`),
			PartErrors: []byte(`{"entries":[{"time":"2026-11-19T10:00:01Z","source":"player","code":"timed_out"}]}`)},
		Snapshot: Snapshot{Server: &ServerSection{Version: "1"}, Jobs: &JobsSection{Mode: "standard"}}}
	if err := WriteBundle(&output, report, []string{SectionJobs}); err != nil {
		t.Fatal(err)
	}
	reader, err := zip.NewReader(bytes.NewReader(output.Bytes()), int64(output.Len()))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, file := range reader.File {
		handle, _ := file.Open()
		content, _ := io.ReadAll(handle)
		_ = handle.Close()
		names[file.Name] = string(content)
	}
	for _, want := range []string{"README.txt", "report.json", "description.txt", "device.json", "screenshot.jpg",
		"server/jobs.json", "logs.json", "logs.txt", "errors.txt"} {
		if _, ok := names[want]; !ok {
			t.Errorf("bundle lacks %s (has %v)", want, names)
		}
	}
	if _, ok := names["server/server.json"]; ok {
		t.Error("an unchosen section was included")
	}
	if !strings.Contains(names["README.txt"], "redacted") || !strings.Contains(names["README.txt"], "removed 2 more") {
		t.Errorf("README = %s", names["README.txt"])
	}
	if _, ok := names["device.txt"]; ok {
		t.Error("only logs and errors have a table")
	}
	logsTable := strings.Split(strings.TrimSpace(names["logs.txt"]), "\n")
	if len(logsTable) != 2 || !strings.HasPrefix(logsTable[0], "time ") ||
		!strings.Contains(logsTable[1], "error api.request_failed  route=GET /api/v1/scenes/{sceneId} status=500") {
		t.Errorf("logs.txt = %q", names["logs.txt"])
	}
	if !strings.Contains(names["errors.txt"], "2026-11-19T10:00:01Z  player timed_out") {
		t.Errorf("errors.txt = %q", names["errors.txt"])
	}
	if BundleName("VLV-7K2M-9QXD") != "velvet-report-vlv-7k2m-9qxd.zip" {
		t.Error("bundle name")
	}
}

// Another account's session, and the scene it names, never stays in a part;
// an owned session names its own scene and rendition, whatever was supplied.
func TestKeepOwnedPlaybackRemovesIdsTheSenderDoesNotOwn(t *testing.T) {
	content := []byte(`{"current":{"sessionId":"mine","sceneId":"someone-elses-scene","playerState":"playing"},"recentSessions":[{"sessionId":"theirs","sceneId":"s2","intent":"remux"},{"sceneId":"s3"},{"sessionId":"mine","renditionId":"forged"}]}`)
	cleaned, changed, err := KeepOwnedPlayback(content, map[string]OwnedSession{"mine": {SceneID: "scene-real", RenditionID: "rendition-real"}})
	// Replaced: the current scene and the forged rendition; removed: theirs
	// (two ids) and the entry with no session (one).
	if err != nil || changed != 5 {
		t.Fatalf("changed %d, %v", changed, err)
	}
	text := string(cleaned)
	for _, gone := range []string{"theirs", "s2", "s3", "someone-elses-scene", "forged"} {
		if strings.Contains(text, gone) {
			t.Errorf("%q survived: %s", gone, text)
		}
	}
	for _, kept := range []string{`"sessionId":"mine"`, `"sceneId":"scene-real"`, `"renditionId":"rendition-real"`, `"intent":"remux"`} {
		if !strings.Contains(text, kept) {
			t.Errorf("%s missing: %s", kept, text)
		}
	}
	// The client left the current rendition out (and discreet mode the scene):
	// nothing is added.
	var document struct {
		Current map[string]any `json:"current"`
	}
	_ = json.Unmarshal(cleaned, &document)
	if _, added := document.Current["renditionId"]; added {
		t.Errorf("a rendition was added to an entry that named none: %s", text)
	}
}

// A source canvas past twice the stored edge is refused before decoding.
func TestReencodeScreenshotRefusesSourcesPastTwiceTheStoredEdge(t *testing.T) {
	huge := pngWithText(t, 1, 1, "a", "b")
	binary.BigEndian.PutUint32(huge[16:20], MaxScreenshotSourceEdge+1)
	binary.BigEndian.PutUint32(huge[20:24], 10)
	if _, err := ReencodeScreenshot(context.Background(), huge); !errors.Is(err, ErrInvalidScreenshot) {
		t.Fatalf("a %d px wide source was accepted: %v", MaxScreenshotSourceEdge+1, err)
	}
	// All decode slots held: a finish waiting on one stops with its context.
	for range cap(decodeSlots) {
		decodeSlots <- struct{}{}
	}
	defer func() {
		for range cap(decodeSlots) {
			<-decodeSlots
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReencodeScreenshot(ctx, pngWithText(t, 8, 8, "a", "b")); !errors.Is(err, ErrScreenshotBusy) {
		t.Fatalf("decode past the semaphore: %v", err)
	}
}

// A manifest's appVersion is a numeric version (or "dev"): anything else,
// an address or a short JWT included, is stored as "unknown".
func TestSanitizeAppVersionKeepsOnlyNumericVersions(t *testing.T) {
	for input, want := range map[string]string{
		"2026.11.20.0900":          "2026.11.20.0900",
		"dev":                      "dev",
		"1.4.2-beta.1":             "unknown",
		"":                         "unknown",
		"192.168.2.3":              "unknown",
		"eyJhbGciOi.eyJzdWIi.c2ln": "unknown",
		"nas.local":                "unknown",
	} {
		if got := SanitizeAppVersion(input, nil); got != want {
			t.Errorf("SanitizeAppVersion(%q) = %q, want %q", input, got, want)
		}
	}
}

// The hostname code shapes Web and native read are Core's.
func TestHostnameListsMatchTheSharedFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "api", "fixtures", "problem-report-redaction-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		GenericTopLevelDomains []string `json:"genericTopLevelDomains"`
		FileExtensionLabels    []string `json:"fileExtensionLabels"`
		CodeReceiverLabels     []string `json:"codeReceiverLabels"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if strings.Join(fixture.GenericTopLevelDomains, ",") != strings.Join(GenericTopLevelDomains, ",") ||
		strings.Join(fixture.FileExtensionLabels, ",") != strings.Join(FileExtensionLabels, ",") ||
		strings.Join(fixture.CodeReceiverLabels, ",") != strings.Join(CodeReceiverLabels, ",") {
		t.Fatal("the hostname lists differ from the shared fixture")
	}
}

// Rejected file names never make redaction quadratic (each rescan used to
// find every later match again): 72 KB of them took half a minute.
func TestRejectedMatchesKeepRedactionLinear(t *testing.T) {
	text := strings.Repeat("a.txt ", 12_000)
	start := time.Now()
	got, count := Redact(text)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("72 KB of file names took %v", elapsed)
	}
	if got != text || count != 0 {
		t.Errorf("file names were changed (%d)", count)
	}
}

// hostCandidates are names a server could have that appear in text: every
// dotted or bare word, and every run of its labels.
func hostCandidates(text string) []string {
	var hosts []string
	for _, word := range regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9.-]*`).FindAllString(text, -1) {
		labels := strings.Split(strings.Trim(word, ".-"), ".")
		for start := range labels {
			for end := start + 1; end <= len(labels); end++ {
				hosts = append(hosts, strings.Join(labels[start:end], "."))
			}
		}
	}
	return hosts
}

// words are what a redacted text still says, placeholders aside.
func revealedWords(text string) map[string]bool {
	words := map[string]bool{}
	for _, word := range regexp.MustCompile(`[A-Za-z0-9]+`).FindAllString(text, -1) {
		words[strings.ToLower(word)] = true
	}
	for _, placeholder := range []string{"token", "secret", "email", "host", "server", "resource", "redacted"} {
		delete(words, placeholder)
	}
	return words
}

// Knowing more of the server's names never redacts less: with any of the
// names a case's text could be, nothing is said that redacting without them
// hid.
func TestKnowingServerNamesNeverRedactsLess(t *testing.T) {
	for _, item := range loadRedactionCases(t) {
		base, _ := RedactWithServerHosts(item.Input, item.ServerHosts)
		hidden := revealedWords(base)
		for _, host := range hostCandidates(item.Input) {
			with, _ := RedactWithServerHosts(item.Input, append([]string{host}, item.ServerHosts...))
			for word := range revealedWords(with) {
				if !hidden[word] {
					t.Errorf("%s: knowing %q reveals %q: %q (without it: %q)", item.Name, host, word, with, base)
				}
			}
		}
	}
}

// Server names are held to DNS limits before anything is compiled, and at
// most MaxServerNames are kept.
func TestServerNamesKeepOnlyValidNames(t *testing.T) {
	long := strings.Repeat("a", 64) + ".example"
	names := NewServerNames([]string{"Velvet.Test:8443", "velvet.test", strings.Repeat("a.", 130) + "b", long,
		"bad_name", "[fe80::1]", "", "[server]"})
	if got := strings.Join(names.List(), ","); got != "velvet.test,fe80::1" {
		t.Fatalf("names = %s", got)
	}
	many := []string{}
	for index := range 20 {
		many = append(many, fmt.Sprintf("host%d", index))
	}
	if got := len(NewServerNames(many).List()); got != MaxServerNames {
		t.Fatalf("kept %d names", got)
	}
}

// The punycode codec against known labels (Web's idn.ts runs the same).
func TestPunycodeMatchesKnownLabels(t *testing.T) {
	for unicode, ascii := range map[string]string{"рф": "p1ai", "пример": "e1afmkfd", "café": "caf-dma",
		"bücher": "bcher-kva", "домашний": "80ahnemhe6f", "ñandú": "and-6ma2c"} {
		if got, ok := punycodeEncode(unicode); !ok || got != ascii {
			t.Errorf("encode %q = %q, want %q", unicode, got, ascii)
		}
		if got, ok := punycodeDecode(ascii); !ok || got != unicode {
			t.Errorf("decode %q = %q, want %q", ascii, got, unicode)
		}
	}
	if forms := hostForms("пример.рф"); len(forms) != 2 || forms[1] != "xn--e1afmkfd.xn--p1ai" {
		t.Errorf("forms = %v", forms)
	}
}

// Every string Core writes into the snapshot is typed as it is built: what is
// neither an enum value nor in its format is left out, never rewritten.
func TestSnapshotIsTypedAsItIsBuilt(t *testing.T) {
	names := NewServerNames([]string{"velvet.homelab", "192.168.1.20"})
	server := TypedServerSection("velvet.homelab", "0123456789abcdef0123456789abcdef01234567",
		map[string]string{"database": "ready", "scanner": "on fire", "gpu0@velvet.homelab": "ready"}, 2, names)
	if server.Version != "unknown" || server.Commit != "0123456789abcdef0123456789abcdef01234567" ||
		server.Health["database"] != "ready" || server.Health["scanner"] != "unknown" || len(server.Health) != 2 ||
		server.PausedHardwareDevices != 2 {
		t.Errorf("server = %+v", server)
	}
	if TypedServerSection("2026.11.20.0900", "abc1234", nil, -1, names).Commit != "" {
		t.Error("a short commit is not the build's own")
	}
	jobs := TypedJobs(JobsSection{Mode: "turbo", Counts: []JobCount{{Type: "library_scan", Status: "queued", Count: 2},
		{Type: "scan /Users/alice", Status: "queued", Count: 1}, {Type: "path_scan", Status: "exploded", Count: 1}},
		FailedLastHour:   []JobFailure{{Type: "generated_asset", Code: "ffmpeg exited 1 on /mnt/alice", Count: 3}},
		ResourcePressure: map[string]int64{"gpu_memory": 1, "nas.alice.example": 2}}, names)
	if jobs.Mode != "unknown" || len(jobs.Counts) != 1 || jobs.FailedLastHour[0].Code != "other" ||
		len(jobs.ResourcePressure) != 1 || jobs.ResourcePressure["gpu_memory"] != 1 {
		t.Errorf("jobs = %+v", jobs)
	}
	routes := NewRouteSet([]string{"GET /api/v1/x", "POST /api/v1/z"})
	errorsTyped := TypedServerErrors([]ServerError{
		{RequestID: "192.168.2.3", Route: "GET /api/v1/x", Code: "internal_error", Status: 500},
		{RequestID: "nas.alice.example", Route: "GET /api/v1/y", Code: "Bearer abc"},
		{RequestID: "3232235796", Route: "GET velvet.homelab/api", Code: "not_found"},
		{RequestID: "6f1c2a9e8b7d4c3f2e1d0c9b8a7f6e5d", Route: "POST /api/v1/z", Code: "x"},
	}, names, routes)
	if errorsTyped[0].RequestID != "" || errorsTyped[0].Route != "GET /api/v1/x" || errorsTyped[0].Status != 500 ||
		errorsTyped[1].RequestID != "" || errorsTyped[1].Route != "" ||
		errorsTyped[1].Code != "other" ||
		errorsTyped[2].RequestID != "" || errorsTyped[2].Route != "" || errorsTyped[2].Code != "not_found" ||
		errorsTyped[3].RequestID != "6f1c2a9e8b7d4c3f2e1d0c9b8a7f6e5d" || errorsTyped[3].Code != "other" {
		t.Errorf("server errors = %+v", errorsTyped)
	}
	session := TypedSession(SessionSection{SessionID: "0195f3a2-1111-7000-8000-000000000001", Found: true,
		Status: "running", Intent: "transcode", Executor: "vaapi", ExecutorDevice: "/dev/dri/renderD129",
		FailureCode: "gpu stalled on velvet.homelab", Width: 99999}, names)
	if session.ExecutorDevice != "vaapi#1" || session.FailureCode != "other" || session.Width != 16384 || session.Status != "running" {
		t.Errorf("session = %+v", session)
	}
}

func TestDeviceLabelsAreABackendAndAnIndex(t *testing.T) {
	for _, item := range []struct{ executor, selector, want string }{
		{"vaapi", "/dev/dri/renderD128", "vaapi#0"},
		{"qsv", "/dev/dri/renderD130", "qsv#2"},
		{"nvidia", "0", "nvidia#0"},
		{"nvidia", "cuda:1", "nvidia#1"},
		{"amf", "/dev/dri/card1", "amf#1"},
		{"videotoolbox", "", "videotoolbox"},
		{"vaapi", "remote:gpu1:/dev/dri/renderD128", "vaapi#0"},
		{"nvidia", "remote:gpu2:1", "nvidia#1"},
		{"videotoolbox", "remote:renderD129:", "videotoolbox"},
		{"vaapi", "/dev/dri/renderD99999", "vaapi"},
		{"software", "/dev/dri/renderD128", ""},
		{"Intel Arc A380 @ nas", "/dev/dri/renderD128", ""},
	} {
		if got := DeviceLabel(item.executor, item.selector); got != item.want {
			t.Errorf("DeviceLabel(%q, %q) = %q, want %q", item.executor, item.selector, got, item.want)
		}
	}
}

// A position is kept only within the owned session's own duration, as Core
// measured it (the reviewer's 2130706433 is 127.0.0.1 as a number).
func TestPlaybackPositionsAreHeldToTheOwnedSessionsDuration(t *testing.T) {
	owned := map[string]OwnedSession{
		"mine":    {SceneID: "scene", DurationMS: 600_000},
		"unknown": {SceneID: "scene"},
	}
	for _, item := range []struct {
		current string
		kept    bool
	}{
		{`{"sessionId":"mine","positionMs":120000}`, true},
		{`{"sessionId":"mine","positionMs":600001}`, false},
		{`{"sessionId":"mine","positionMs":2130706433}`, false},
		{`{"sessionId":"unknown","positionMs":1000}`, false},
		{`{"sessionId":"theirs","positionMs":1000}`, false},
		{`{"positionMs":1000}`, false},
	} {
		cleaned, _, err := KeepOwnedPlayback([]byte(`{"current":`+item.current+`}`), owned)
		if err != nil {
			t.Fatal(err)
		}
		if kept := strings.Contains(string(cleaned), "positionMs"); kept != item.kept {
			t.Errorf("%s: position kept = %v (%s)", item.current, kept, cleaned)
		}
	}
}

// The ring names only the ids Core issued, per owner.
func TestTheErrorRingKnowsWhichIDsItIssuedToWhom(t *testing.T) {
	ring := NewErrorRing()
	ring.Record(ServerError{RequestID: "d1a2b3c4d5e6f708", OwnerDigest: "me", At: time.Now()})
	ring.Record(ServerError{RequestID: "e1a2b3c4d5e6f708", OwnerDigest: "them", At: time.Now()})
	issued := ring.IssuedTo("me")
	if !issued["d1a2b3c4d5e6f708"] || issued["e1a2b3c4d5e6f708"] || len(issued) != 1 {
		t.Errorf("issued = %v", issued)
	}
	part, err := SanitizeJSONPart(context.Background(), PartErrors, []byte(`{"entries":[
		{"time":"2026-11-19T10:00:00Z","source":"server","code":"not_found","requestId":"alice-private-token"},
		{"time":"2026-11-19T10:00:00Z","source":"server","code":"not_found","requestId":"d1a2b3c4d5e6f708"}]}`),
		PartOptions{KnownRequestID: func(id string) bool { return issued[id] }})
	if err != nil || strings.Contains(string(part.Content), "alice-private-token") ||
		strings.Join(part.RequestIDs, ",") != "d1a2b3c4d5e6f708" {
		t.Errorf("content = %s, ids %v, %v", part.Content, part.RequestIDs, err)
	}
}
