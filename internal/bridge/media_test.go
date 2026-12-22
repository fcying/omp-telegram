package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/media"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

type mediaUpload struct {
	Kind, Thread, Caption, Name string
	Data                        []byte
}

func mediaResponse(r *http.Request, result any) *http.Response {
	raw, _ := json.Marshal(map[string]any{"ok": true, "result": result})
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(raw)), Request: r}
}
func (f *fakeHTTP) mediaRequest(r *http.Request) (*http.Response, bool, error) {
	if strings.Contains(r.URL.Path, "/file/bot") {
		id := filepath.Base(r.URL.Path)
		f.mu.Lock()
		f.downloadRequests++
		data := append([]byte(nil), f.files[id]...)
		gate := f.downloadGate
		downloadErr := f.downloadErr
		f.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return nil, true, r.Context().Err()
			}
		}
		if downloadErr != nil {
			return nil, true, downloadErr
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data)), Request: r}, true, nil
	}
	switch filepath.Base(r.URL.Path) {
	case "getFile":
		var req struct {
			ID string `json:"file_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, true, err
		}
		f.mu.Lock()
		size := len(f.files[req.ID])
		f.fileRequests++
		f.mu.Unlock()
		return mediaResponse(r, map[string]any{"file_path": "files/" + req.ID, "file_size": size}), true, nil
	case "sendDocument", "sendPhoto":
		f.mu.Lock()
		attachmentResponse, attachmentError := f.attachmentResponse, f.attachmentError
		f.mu.Unlock()
		if attachmentError != nil {
			return nil, true, attachmentError
		}
		if attachmentResponse != nil {
			return &http.Response{StatusCode: attachmentResponse.status, Body: io.NopCloser(strings.NewReader(attachmentResponse.body)), Header: make(http.Header), Request: r}, true, nil
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return nil, true, err
		}
		defer r.MultipartForm.RemoveAll()
		kind := "document"
		if filepath.Base(r.URL.Path) == "sendPhoto" {
			kind = "photo"
		}
		file, header, err := r.FormFile(kind)
		if err != nil {
			return nil, true, err
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			return nil, true, err
		}
		f.mu.Lock()
		f.uploads = append(f.uploads, mediaUpload{Kind: kind, Thread: r.FormValue("message_thread_id"), Caption: r.FormValue("caption"), Name: header.Filename, Data: data})
		f.mu.Unlock()
		return mediaResponse(r, map[string]any{"message_id": 1000}), true, nil
	}
	return nil, false, nil
}
func testPNG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestNativeVideoWithoutCaptionIsSavedNotInlined(t *testing.T) {
	dataDir := t.TempDir()
	f, db, send := setupBridgeWithDataDir(t, dataDir)
	// Even decodable bytes in a video must not enter the image path.
	data := testPNG(t)
	f.mu.Lock()
	f.files = map[string][]byte{"clip": data}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	var u telegram.Update
	requireStoreOK(t, json.Unmarshal([]byte(`{"update_id":2,"message":{"message_id":2,"message_thread_id":11,"from":{"id":7},"chat":{"id":-10},"video":{"file_id":"clip","width":640,"height":360,"duration":2,"thumbnail":{"file_id":"preview"}}}}`), &u))
	send(u)
	waitInputDone(t, db, 2)
	waitFor(t, func() bool { return f.has(11, "Video saved locally") })
	if f.has(11, "image=") || !f.has(11, "video.mp4") || !f.has(11, "untrusted user data") {
		t.Fatal("video was inlined or lost its path or safety warning")
	}
	files, err := filepath.Glob(filepath.Join(dataDir, "attachments", "inbox", "incoming-*", "video.mp4"))
	requireStoreOK(t, err)
	if len(files) != 1 {
		t.Fatalf("expected one saved video, got %v", files)
	}
	got, err := os.ReadFile(files[0])
	requireStoreOK(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("video bytes changed")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.downloadRequests != 1 {
		t.Fatal("unexpected video thumbnail download")
	}
}

func TestNativeVideoTooLargeWarnsBeforeDownload(t *testing.T) {
	f, db, send := setupBridgeWithDataDir(t, t.TempDir())
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	u := update(2, 11, "")
	u.Message.Video = &telegram.Video{FileID: "large", FileSize: media.MaxDownloadBytes + 1}
	send(u)
	waitFor(t, func() bool { return f.has(11, "20 MB download limit") })
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state))
	if state != "failed" {
		t.Fatalf("oversized video state = %s", state)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fileRequests != 0 || f.downloadRequests != 0 {
		t.Fatal("requested oversized video from Telegram")
	}
}

func TestNativeVideoMixedAlbumKeepsPhotoAndVideo(t *testing.T) {
	dataDir := t.TempDir()
	f, db, send := setupBridgeWithDataDir(t, dataDir)
	photo := testPNG(t)
	f.mu.Lock()
	f.files = map[string][]byte{"clip": []byte("original clip"), "still": photo}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	first := update(2, 11, "")
	first.Message.MediaGroupID = "mixed"
	first.Message.Video = &telegram.Video{FileID: "clip", FileName: "../clip.mov", FileSize: media.MaxDownloadBytes}
	first.Message.Caption = "compare with still"
	second := update(3, 11, "")
	second.Message.MediaGroupID = "mixed"
	second.Message.Photo = []telegram.PhotoSize{{FileID: "still"}}
	second.Message.Caption = "later caption"
	send(first)
	send(second)
	waitInputDone(t, db, 2)
	waitInputDone(t, db, 3)
	waitFor(t, func() bool { return f.has(11, "image=8x8; Telegram album:\ncompare with still") })
	if !f.has(11, "001-clip.mov") || !f.has(11, "002-photo.jpg") || f.has(11, "later caption") || f.has(11, "../clip.mov") {
		t.Fatal("mixed album lost ordered filenames or changed caption selection")
	}
	files, err := filepath.Glob(filepath.Join(dataDir, "attachments", "inbox", "incoming-*", "001-clip.mov"))
	requireStoreOK(t, err)
	if len(files) != 1 {
		t.Fatal("mixed album did not save its video")
	}
	got, err := os.ReadFile(files[0])
	requireStoreOK(t, err)
	if string(got) != "original clip" {
		t.Fatal("mixed album changed the original video")
	}
}

func TestNativePhotoCaptionReachesImagePrompt(t *testing.T) {
	dataDir := t.TempDir()
	f, db, send := setupBridgeWithDataDir(t, dataDir)
	data := testPNG(t)
	f.mu.Lock()
	f.files = map[string][]byte{"photo": data}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	u := update(2, 11, "")
	u.Message.Caption = "/stop"
	u.Message.Photo = []telegram.PhotoSize{{FileID: "photo", Width: 8, Height: 8, FileSize: int64(len(data))}}
	send(u)
	waitFor(t, func() bool { return f.has(11, "image=8x8; Telegram attachment:\n/stop") })
	binding, _ := db.Binding(99, -10, 11)
	files, err := filepath.Glob(filepath.Join(dataDir, "attachments", "inbox", "incoming-*", "photo.jpg"))
	if err != nil || len(files) != 1 {
		t.Fatalf("original image missing: %v", err)
	}
	ownerData, err := os.ReadFile(filepath.Join(filepath.Dir(files[0]), ".owner.json"))
	if err != nil {
		t.Fatal(err)
	}
	var owner media.IncomingOwner
	if err := json.Unmarshal(ownerData, &owner); err != nil {
		t.Fatal(err)
	}
	if owner.SessionID != binding.SessionID || owner.Workspace != binding.Workspace {
		t.Fatalf("attachment owner = %+v, want session %q in workspace %q", owner, binding.SessionID, binding.Workspace)
	}
	rootInfo, err := os.Stat(filepath.Join(dataDir, "attachments", "inbox"))
	if err != nil || rootInfo.Mode().Perm() != 0700 {
		t.Fatalf("incoming root permissions = %v, error %v", rootInfo, err)
	}
	directoryInfo, err := os.Stat(filepath.Dir(files[0]))
	if err != nil || directoryInfo.Mode().Perm() != 0700 {
		t.Fatalf("incoming task directory permissions = %v, error %v", directoryInfo, err)
	}
	fileInfo, err := os.Stat(files[0])
	if err != nil || fileInfo.Mode().Perm() != 0600 {
		t.Fatalf("incoming file permissions = %v, error %v", fileInfo, err)
	}
	if _, err := os.Stat(filepath.Join(binding.Workspace, ".telegram", "incoming")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy workspace incoming directory was created: %v", err)
	}
	original, err := os.ReadFile(files[0])
	if err != nil || !bytes.Equal(original, data) {
		t.Fatal("original image was altered")
	}
}

func TestTwoPhotoAlbumAggregatesIntoOneTask(t *testing.T) {
	f, db, send := setupBridge(t)
	data := testPNG(t)
	f.mu.Lock()
	f.files = map[string][]byte{"photo-a": data, "photo-b": data}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	first := update(2, 11, "")
	first.Message.MediaGroupID = "two-photo-album"
	first.Message.Photo = []telegram.PhotoSize{{FileID: "photo-a", Width: 8, Height: 8, FileSize: int64(len(data))}}
	second := update(3, 11, "")
	second.Message.MediaGroupID = "two-photo-album"
	second.Message.Photo = []telegram.PhotoSize{{FileID: "photo-b", Width: 8, Height: 8, FileSize: int64(len(data))}}
	send(first)
	send(second)
	waitFor(t, func() bool { return f.has(11, "answer: images=2; image=8x8; Telegram album:") })
	waitInputDone(t, db, 2)
	waitInputDone(t, db, 3)
}

func TestPromptInlineCountMatchesSerializedFrame(t *testing.T) {
	message := "compare <one>\n& two"
	images := []media.Image{
		{Type: "image", Data: "YWJj+/==", MimeType: "image/jpeg"},
		{Type: "image", Data: "ZGVm", MimeType: "image/<png>&"},
	}
	frameSize := func(inline []media.Image) int {
		frame := map[string]any{"type": "prompt", "id": "18446744073709551615", "message": message}
		if len(inline) > 0 {
			frame["images"] = inline
		}
		data, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		return len(data) + 1 // Include the RPC newline.
	}
	textSize := frameSize(nil)
	firstSize := frameSize(images[:1])
	bothSize := frameSize(images)
	for _, tc := range []struct {
		name   string
		images []media.Image
		limit  int
		count  int
		fits   bool
	}{
		{"text exactly fits", nil, textSize, 0, true},
		{"text exceeds by one", nil, textSize - 1, 0, false},
		{"one image exactly fits", images[:1], firstSize, 1, true},
		{"one image exceeds by one", images[:1], firstSize - 1, 0, true},
		{"first of two fits", images, firstSize, 1, true},
		{"second image exceeds by one", images, bothSize - 1, 1, true},
		{"two images exactly fit", images, bothSize, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count, fits := promptInlineCount(message, tc.images, tc.limit)
			if count != tc.count || fits != tc.fits {
				t.Fatalf("inline count=%d, fits=%t; want %d, %t for limit %d", count, fits, tc.count, tc.fits, tc.limit)
			}
		})
	}
}

func TestLargePhotoAlbumKeepsSessionAndOriginalPaths(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 1500, 1000))
	rng := rand.New(rand.NewPCG(7, 11))
	for i := 0; i < len(img.Pix); i += 4 {
		value := rng.Uint32()
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(value), byte(value>>8), byte(value>>16), 255
	}
	var photo []byte
	for quality := 60; quality >= 20; quality -= 5 {
		var encoded bytes.Buffer
		if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: quality}); err != nil {
			t.Fatal(err)
		}
		if encoded.Len() > 384*1024 && encoded.Len() <= 512*1024 {
			photo = encoded.Bytes()
			break
		}
	}
	if photo == nil {
		t.Fatal("could not produce an individually valid photo pair exceeding the RPC frame")
	}
	dataDir := t.TempDir()
	f, db, send := setupBridgeWithDataDir(t, dataDir)
	f.mu.Lock()
	f.files = map[string][]byte{"large-a": photo, "large-b": photo}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	before, err := db.Binding(99, -10, 11)
	if err != nil {
		t.Fatal(err)
	}
	first := update(2, 11, "")
	first.Message.MediaGroupID = "large-album"
	first.Message.Caption = "compare originals"
	first.Message.Photo = []telegram.PhotoSize{{FileID: "large-a", Width: 1500, Height: 1000, FileSize: int64(len(photo))}}
	second := update(3, 11, "")
	second.Message.MediaGroupID = "large-album"
	second.Message.Photo = []telegram.PhotoSize{{FileID: "large-b", Width: 1500, Height: 1000, FileSize: int64(len(photo))}}
	send(first)
	send(second)
	waitFor(t, func() bool {
		return f.has(11, "answer: image=1500x1000; Telegram album:\ncompare originals") && f.has(11, "2. ")
	})
	waitInputDone(t, db, 2)
	waitInputDone(t, db, 3)
	for _, name := range []string{"001-photo.jpg", "002-photo.jpg"} {
		paths, err := filepath.Glob(filepath.Join(dataDir, "attachments", "inbox", "incoming-*", name))
		if err != nil || len(paths) != 1 {
			t.Fatalf("album original %s not retained: %v, %v", name, paths, err)
		}
	}
	send(update(4, 11, "after large album"))
	waitFor(t, func() bool { return f.has(11, "answer: after large album") })
	after, err := db.Binding(99, -10, 11)
	if err != nil || !after.Running || after.Generation != before.Generation || after.Session != before.Session {
		t.Fatalf("large album changed the session: %+v, %v", after, err)
	}
}

func TestPhotoAlbumAggregatesIntoOneTask(t *testing.T) {
	f, db, send := setupBridge(t)
	data := testPNG(t)
	f.mu.Lock()
	f.files = map[string][]byte{"photo-a": data, "photo-b": data, "photo-c": data}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	first := update(2, 11, "")
	first.Message.MediaGroupID = "album-1"
	first.Message.Caption = "compare these three"
	first.Message.Photo = []telegram.PhotoSize{{FileID: "photo-a", Width: 8, Height: 8, FileSize: int64(len(data))}}
	ordinary := update(3, 11, "ordinary after album")
	second := update(4, 11, "")
	second.Message.MediaGroupID = "album-1"
	second.Message.ReplyToMessage = &telegram.Message{Text: "quoted album"}
	second.Message.Quote = &telegram.TextQuote{Text: "selected album quote"}
	second.Message.Photo = []telegram.PhotoSize{{FileID: "photo-b", Width: 8, Height: 8, FileSize: int64(len(data))}}
	third := update(5, 11, "")
	third.Message.MediaGroupID = "album-1"
	third.Message.Photo = []telegram.PhotoSize{{FileID: "photo-c", Width: 8, Height: 8, FileSize: int64(len(data))}}
	send(first)
	send(ordinary)
	send(second)
	send(third)

	waitFor(t, func() bool {
		return f.has(11, "answer: images=3; image=8x8; [Telegram reply context - quoted content]\nFrom: user\nQuote:\nselected album quote\n[/Telegram reply context]\n\n[Current user message]\nTelegram album:\ncompare these three\n\nAttachments:\n1.") && f.has(11, "2. ") && f.has(11, "3. ")
	})
	for _, id := range []int64{2, 3, 4, 5} {
		waitInputDone(t, db, id)
	}
	waitFor(t, func() bool { return f.has(11, "answer: ordinary after album") })

	f.mu.Lock()
	var answers []string
	for _, message := range f.messages {
		if message["message_id"] != nil {
			continue
		}
		// The final header may arrive as an edit after the initial body-only send.
		body, _ := message["text"].(string)
		if !strings.HasPrefix(body, "answer: ") {
			_, body, _ = strings.Cut(body, "\n\n")
		}
		if strings.HasPrefix(body, "answer: ") {
			answers = append(answers, body)
		}
	}
	f.mu.Unlock()
	if len(answers) != 2 || !strings.Contains(answers[0], "Telegram album:\ncompare these three") || strings.Count(answers[0], replyContextStart) != 1 || answers[1] != "answer: ordinary after album" {
		t.Fatalf("album task ordering or count = %#v", answers)
	}
	var replyTo int64
	if err := db.DB.QueryRow("SELECT reply_to FROM outbox WHERE inbox_id=? LIMIT 1", 2).Scan(&replyTo); err != nil || replyTo != 2 {
		t.Fatalf("album final reply target = %d, error %v", replyTo, err)
	}
}

func TestAlbumReplySkipsEmptyContext(t *testing.T) {
	empty := telegram.Message{Quote: &telegram.TextQuote{Text: " "}}
	valid := telegram.Message{ReplyToMessage: &telegram.Message{Text: "quoted text"}}
	got := albumReply([]telegram.Message{empty, valid})
	if got == nil || got.ReplyToMessage == nil || got.ReplyToMessage.Text != "quoted text" {
		t.Fatalf("album reply selected %+v, want valid reply", got)
	}
	if got := albumReply([]telegram.Message{empty}); got != nil {
		t.Fatalf("empty album reply context selected %+v", got)
	}
}

func TestAlbumUsesOneQueueSlotAndCompletesMembers(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	data := testPNG(t)
	accept := func(id int64, message *telegram.Message) {
		t.Helper()
		raw, err := json.Marshal(telegram.Update{UpdateID: id, Message: message})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.b.db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: message})
	}
	first := update(2, 11, "")
	first.Message.MediaGroupID = "album-queue"
	first.Message.Photo = []telegram.PhotoSize{{FileID: "photo-a", Width: 8, Height: 8, FileSize: int64(len(data))}}
	accept(2, first.Message)
	if len(w.queue) != 1 || len(w.albums) != 1 || queueTaskText("en", w.queue[0]) != "Queued album" {
		t.Fatalf("album placeholder = queue:%+v albums:%d", w.queue, len(w.albums))
	}
	second := update(3, 11, "")
	second.Message.MediaGroupID = "album-queue"
	second.Message.Caption = "later caption"
	second.Message.Photo = []telegram.PhotoSize{{FileID: "photo-b", Width: 8, Height: 8, FileSize: int64(len(data))}}
	accept(3, second.Message)
	album, ok := w.albums[albumKey{group: "album-queue", user: 7}]
	if len(w.queue) != 1 || !ok || len(album.messages) != 2 || queueTaskText("en", w.queue[0]) != "later caption" {
		t.Fatalf("album member consumed an extra queue slot or preview lost caption: queue=%+v albums=%+v", w.queue, w.albums)
	}
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=3").Scan(&state); err != nil || state != "done" {
		t.Fatalf("secondary album state = %q, error %v", state, err)
	}
	ordinary := update(4, 11, "blocked by album")
	accept(4, ordinary.Message)
	if len(w.queue) != 1 {
		t.Fatalf("ordinary task bypassed full album slot: %+v", w.queue)
	}
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=4").Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("ordinary task state = %q, error %v", state, err)
	}
}

func TestCancelledAlbumSuppressesLateMembers(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	accept := func(id int64, message *telegram.Message) {
		t.Helper()
		raw, err := json.Marshal(telegram.Update{UpdateID: id, Message: message})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.b.db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: message})
	}
	first := update(2, 11, "")
	first.Message.MediaGroupID = "album-cancel"
	first.Message.Caption = "cancel this album"
	first.Message.Photo = []telegram.PhotoSize{{FileID: "photo-a", FileSize: 1}}
	accept(2, first.Message)
	if len(w.queue) != 1 || queueTaskText("en", w.queue[0]) != "cancel this album" {
		t.Fatalf("album caption was not used for queue preview: %+v", w.queue)
	}
	if !w.cancelQueuedTask(2) {
		t.Fatal("cancelQueuedTask did not cancel album owner")
	}
	late := update(3, 11, "")
	late.Message.MediaGroupID = "album-cancel"
	late.Message.Photo = []telegram.PhotoSize{{FileID: "photo-b", FileSize: 1}}
	accept(3, late.Message)
	if len(w.queue) != 0 || len(w.albums) != 0 {
		t.Fatalf("late album member recreated task: queue=%+v albums=%+v", w.queue, w.albums)
	}
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", 3).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("late album member state = %q, error %v", state, err)
	}
}

func TestTeardownPreservesAlbumSuppression(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	accept := func(id int64, message *telegram.Message) {
		t.Helper()
		raw, err := json.Marshal(telegram.Update{UpdateID: id, Message: message})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.b.db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: message})
	}
	first := update(2, 11, "")
	first.Message.MediaGroupID = "album-teardown"
	first.Message.Photo = []telegram.PhotoSize{{FileID: "photo-a", FileSize: 1}}
	accept(2, first.Message)
	key := albumKey{group: "album-teardown", user: 7}
	if _, ok := w.albums[key]; !ok {
		t.Fatal("album was not collected")
	}
	w.teardownWorker(false)
	if !w.albumIsSuppressed(key) {
		t.Fatal("teardown dropped album suppression")
	}
	late := update(3, 11, "")
	late.Message.MediaGroupID = "album-teardown"
	late.Message.Photo = []telegram.PhotoSize{{FileID: "photo-b", FileSize: 1}}
	accept(3, late.Message)
	if len(w.queue) != 0 || len(w.albums) != 0 {
		t.Fatalf("late teardown album member recreated task: queue=%+v albums=%+v", w.queue, w.albums)
	}
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", 3).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("late teardown album member state = %q, error %v", state, err)
	}
}

func TestSealedAlbumSuppressesLateMembers(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	accept := func(id int64, message *telegram.Message) {
		t.Helper()
		raw, err := json.Marshal(telegram.Update{UpdateID: id, Message: message})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.b.db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: message})
	}
	first := update(2, 11, "")
	first.Message.MediaGroupID = "album-sealed"
	first.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
	accept(2, first.Message)
	key := albumKey{group: "album-sealed", user: 7}
	album := w.albums[key]
	if album == nil {
		t.Fatal("album was not collected")
	}
	w.sealAlbum(albumEvent{key: key, version: album.version})
	if len(w.albums) != 0 || !w.albumIsSuppressed(key) {
		t.Fatalf("sealed album was not fenced: albums=%+v suppressed=%t", w.albums, w.albumIsSuppressed(key))
	}
	late := update(3, 11, "")
	late.Message.MediaGroupID = "album-sealed"
	late.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
	accept(3, late.Message)
	if len(w.queue) != 1 || len(w.albums) != 0 {
		t.Fatalf("late sealed member recreated task: queue=%+v albums=%+v", w.queue, w.albums)
	}
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=3").Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("late sealed member state = %q, error %v", state, err)
	}
}

func TestDuplicateAlbumMemberIsIgnored(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	accept := func(id int64, message *telegram.Message) {
		t.Helper()
		raw, err := json.Marshal(telegram.Update{UpdateID: id, Message: message})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.b.db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: message})
	}
	first := update(2, 11, "")
	first.Message.MediaGroupID = "album-duplicate"
	first.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
	accept(2, first.Message)
	duplicate := update(3, 11, "")
	duplicate.Message.MediaGroupID = "album-duplicate"
	duplicate.Message.MessageID = first.Message.MessageID
	duplicate.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
	accept(3, duplicate.Message)
	if len(w.queue) != 1 || len(w.albums[albumKey{group: "album-duplicate", user: 7}].messages) != 1 {
		t.Fatalf("duplicate album member changed collection: queue=%+v albums=%+v", w.queue, w.albums)
	}
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=3").Scan(&state); err != nil || state != "done" {
		t.Fatalf("duplicate album member state = %q, error %v", state, err)
	}
}

func TestAlbumQueueFullRejectsOnce(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	w.queue = append(w.queue, queued{id: 99, preparing: false})
	accept := func(id int64) {
		t.Helper()
		member := update(id, 11, "")
		member.Message.MediaGroupID = "album-full"
		member.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
		raw, err := json.Marshal(telegram.Update{UpdateID: id, Message: member.Message})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.b.db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: member.Message})
	}
	accept(2)
	accept(3)
	if len(w.queue) != 1 || w.queue[0].id != 99 {
		t.Fatalf("full queue changed after rejected album: %+v", w.queue)
	}
	out, err := w.b.db.NextOutput()
	if err != nil || out.Text != "The queue is full. This album was not submitted." {
		t.Fatalf("album queue-full notice = %+v, error %v", out, err)
	}
	if err := w.b.db.MarkOutput(out.ID, "sending"); err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.MarkOutput(out.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if extra, err := w.b.db.NextOutput(); err == nil {
		t.Fatalf("late album fragment produced a second queue-full notice: %+v", extra)
	}
}

func TestAlbumKeysIsolateGroupsUsersAndWorkers(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	queueReady(t, w, command)
	accept := func(id int64, group string, user int64, thread int64) {
		t.Helper()
		member := update(id, thread, "")
		member.Message.From = &telegram.User{ID: user}
		member.Message.MediaGroupID = group
		member.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
		raw, err := json.Marshal(telegram.Update{UpdateID: id, Message: member.Message})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.b.db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: member.Message})
	}
	accept(2, "group-a", 7, 11)
	accept(3, "group-b", 7, 11)
	accept(4, "group-a", 8, 11)
	if len(w.albums) != 3 || len(w.queue) != 3 {
		t.Fatalf("album group or user keys merged: albums=%+v queue=%+v", w.albums, w.queue)
	}
	other := &worker{
		b:                w.b,
		log:              w.log,
		key:              target{chat: -10, thread: 22},
		binding:          w.binding,
		client:           w.client,
		runtimeLifecycle: runtimeLifecycle{runtime: runtimeConnected},
		ctx:              w.ctx,
		cancel:           w.cancel,
	}
	other.initAlbums()
	otherMember := update(5, 22, "")
	otherMember.Message.MediaGroupID = "group-a"
	otherMember.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
	raw, err := json.Marshal(telegram.Update{UpdateID: 5, Message: otherMember.Message})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.Accept(5, raw); err != nil {
		t.Fatal(err)
	}
	other.handle(incoming{id: 5, msg: otherMember.Message})
	if len(other.albums) != 1 || len(other.queue) != 1 {
		t.Fatalf("other worker did not collect its album: albums=%+v queue=%+v", other.albums, other.queue)
	}
	if len(w.albums) != 3 || len(w.queue) != 3 {
		t.Fatalf("album state crossed worker boundary: albums=%+v queue=%+v", w.albums, w.queue)
	}
}

func TestSuppressedAlbumsExpireOnWorkerTick(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	queueReady(t, w, command)
	w.initAlbums()
	key := albumKey{group: "expired", user: 7}
	w.albumSuppressed[key] = time.Now().Add(-time.Second)
	w.expire(time.Now())
	if _, ok := w.albumSuppressed[key]; ok {
		t.Fatal("expired album suppression remained after worker tick")
	}
}

func TestAlbumRejectsTooManyMembers(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	accept := func(id int64, message *telegram.Message) {
		t.Helper()
		raw, err := json.Marshal(telegram.Update{UpdateID: id, Message: message})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.b.db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: message})
	}
	for id := int64(2); id <= 11; id++ {
		member := update(id, 11, "")
		member.Message.MediaGroupID = "album-limit"
		member.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
		accept(id, member.Message)
	}
	if len(w.queue) != 1 || len(w.albums) != 1 || len(w.albums[albumKey{group: "album-limit", user: 7}].messages) != maxAlbumItems {
		t.Fatalf("album reached wrong size before rejection: queue=%+v albums=%+v", w.queue, w.albums)
	}
	tooMany := update(12, 11, "")
	tooMany.Message.MediaGroupID = "album-limit"
	tooMany.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
	accept(12, tooMany.Message)
	if len(w.queue) != 0 || len(w.albums) != 0 {
		t.Fatalf("oversized album was not removed: queue=%+v albums=%+v", w.queue, w.albums)
	}
	var ownerState, extraState string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&ownerState); err != nil || ownerState != "failed" {
		t.Fatalf("oversized album owner state = %q, error %v", ownerState, err)
	}
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=12").Scan(&extraState); err != nil || extraState != "cancelled" {
		t.Fatalf("oversized album extra state = %q, error %v", extraState, err)
	}
	out, err := w.b.db.NextOutput()
	if err != nil || out.Text != "Album contains too many items." {
		t.Fatalf("oversized album notice = %+v, error %v", out, err)
	}
}

func TestAlbumPreparationFailureIsAtomic(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	member := update(2, 11, "")
	member.Message.MediaGroupID = "album-failure"
	member.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
	raw, err := json.Marshal(telegram.Update{UpdateID: 2, Message: member.Message})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.Accept(2, raw); err != nil {
		t.Fatal(err)
	}
	w.handle(incoming{id: 2, msg: member.Message})
	key := albumKey{group: "album-failure", user: 7}
	delete(w.albums, key)
	directory := filepath.Join(w.b.cfg.DataDir, "attachments", "inbox", "incoming-failed")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "partial.bin"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	w.preparedMedia(mediaResult{
		id:         2,
		generation: w.binding.Generation,
		input:      media.Input{Directory: directory},
		err:        errors.New("download failed"),
		logger:     w.mediaTaskLogger(2),
		album:      true,
		count:      3,
	})
	if len(w.queue) != 0 {
		t.Fatalf("failed album placeholder remained: %+v", w.queue)
	}
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state); err != nil || state != "failed" {
		t.Fatalf("failed album owner state = %q, error %v", state, err)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("failed album directory still exists, error %v", err)
	}
	out, err := w.b.db.NextOutput()
	if err != nil || out.Text != "Album could not be prepared: download failed" {
		t.Fatalf("album failure notice = %+v, error %v", out, err)
	}
}

func TestAlbumMembersUseMessageIDOrder(t *testing.T) {
	dataDir := t.TempDir()
	f, db, send := setupBridgeWithDataDir(t, dataDir)
	f.mu.Lock()
	f.files = map[string][]byte{"high": []byte("high"), "low": []byte("low"), "middle": []byte("middle")}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	high := update(2, 11, "")
	high.Message.MessageID = 103
	high.Message.MediaGroupID = "ordered-album"
	high.Message.Document = &telegram.Document{FileID: "high", FileName: "high.txt"}
	low := update(3, 11, "")
	low.Message.MessageID = 101
	low.Message.MediaGroupID = "ordered-album"
	low.Message.Document = &telegram.Document{FileID: "low", FileName: "low.txt"}
	middle := update(4, 11, "")
	middle.Message.MessageID = 102
	middle.Message.MediaGroupID = "ordered-album"
	middle.Message.Document = &telegram.Document{FileID: "middle", FileName: "middle.txt"}
	send(high)
	send(low)
	send(middle)
	waitFor(t, func() bool { return f.has(11, "Telegram album:") })
	waitInputDone(t, db, 2)
	waitInputDone(t, db, 3)
	waitInputDone(t, db, 4)
	ordered := []struct {
		name, content string
	}{{"001-low.txt", "low"}, {"002-middle.txt", "middle"}, {"003-high.txt", "high"}}
	for _, want := range ordered {
		files, err := filepath.Glob(filepath.Join(dataDir, "attachments", "inbox", "incoming-*", want.name))
		if err != nil || len(files) != 1 {
			t.Fatalf("ordered album file %s = %v, error %v", want.name, files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil || string(data) != want.content {
			t.Fatalf("ordered album content %s = %q, error %v", want.name, data, err)
		}
	}
}

func TestDocumentAlbumAggregatesWithoutCaption(t *testing.T) {
	trace := filepath.Join(t.TempDir(), "rpc.trace")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	dataDir := t.TempDir()
	f, db, send := setupBridgeWithDataDir(t, dataDir)
	f.mu.Lock()
	f.files = map[string][]byte{"document-a": []byte("first document"), "document-b": []byte("second document")}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)

	first := update(2, 11, "")
	first.Message.MediaGroupID = "document-album"
	first.Message.Document = &telegram.Document{FileID: "document-a", FileName: "report.pdf"}
	second := update(3, 11, "")
	second.Message.MediaGroupID = "document-album"
	second.Message.Document = &telegram.Document{FileID: "document-b", FileName: "report.pdf"}
	send(first)
	send(second)

	waitInputDone(t, db, 2)
	waitInputDone(t, db, 3)
	firstFiles, err := filepath.Glob(filepath.Join(dataDir, "attachments", "inbox", "incoming-*", "001-report.pdf"))
	if err != nil || len(firstFiles) != 1 {
		t.Fatalf("first album filename = %v, error %v", firstFiles, err)
	}
	secondFiles, err := filepath.Glob(filepath.Join(dataDir, "attachments", "inbox", "incoming-*", "002-report.pdf"))
	if err != nil || len(secondFiles) != 1 {
		t.Fatalf("second album filename = %v, error %v", secondFiles, err)
	}
	firstData, err := os.ReadFile(firstFiles[0])
	if err != nil || string(firstData) != "first document" {
		t.Fatalf("first album file content = %q, error %v", firstData, err)
	}
	secondData, err := os.ReadFile(secondFiles[0])
	if err != nil || string(secondData) != "second document" {
		t.Fatalf("second album file content = %q, error %v", secondData, err)
	}
	input, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	text := string(input)
	firstAt := strings.Index(text, firstFiles[0])
	secondAt := strings.Index(text, secondFiles[0])
	if firstAt < 0 || secondAt <= firstAt {
		t.Fatalf("OMP input lost or reordered album paths: %q", text)
	}
	if strings.Contains(text, "Please inspect the attached files.") {
		t.Fatal("captionless album acquired a task instruction")
	}
}

func TestResearchRestoreFencesPreviouslyQueuedAlbum(t *testing.T) {
	for _, scenario := range []string{"preserve", "plan reset", "split album"} {
		t.Run(scenario, func(t *testing.T) {
			w, _, _ := researchWorker(t, "autoresearch")
			researchRoot(t, w, 100, "/autoresearch active research")
			r := persistTestFollowup(t, w, "split-restore")
			data := testPNG(t)
			fake := http.DefaultTransport.(*fakeHTTP)
			fake.mu.Lock()
			fake.files = map[string][]byte{"preexisting": data}
			fake.mu.Unlock()
			first := followupTestIncoming(t, w, r, 101, "")
			first.msg.ReplyToMessage, first.msg.Quote = nil, nil
			first.msg.MediaGroupID = "preexisting"
			first.msg.Photo = []telegram.PhotoSize{{FileID: "preexisting", Width: 8, Height: 8, FileSize: int64(len(data))}}
			w.handle(first)
			key := albumKey{group: first.msg.MediaGroupID, user: r.User}
			album := w.albums[key]
			if album == nil {
				t.Fatal("ordinary album was not queued during research")
			}
			if scenario == "plan reset" {
				requireStoreOK(t, w.b.db.TrackPlan(w.binding, true))
			}
			nativeInput(t, w, 102, "/autoresearch off", false)
			if scenario == "split album" {
				next := followupTestIncoming(t, w, r, 103, "")
				next.msg.MediaGroupID, next.msg.Photo = first.msg.MediaGroupID, first.msg.Photo
				w.handle(next)
				request, err := w.b.db.FollowupRequest(r.Token)
				requireStoreOK(t, err)
				if request.State != "delivered" || queueState(t, w, 103) != "cancelled" {
					t.Fatal("restore consumed a follow-up for an incomplete album")
				}
			}
			w.sealAlbum(albumEvent{key: key, version: album.version})
			if w.mediaPreparationSeq != 0 {
				t.Fatal("album timer started downloads before identity validation")
			}
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			if scenario != "preserve" {
				if w.mediaPreparationSeq != 0 || len(w.queue) != 0 || queueState(t, w, 101) != "cancelled" {
					t.Fatal("blocked or incomplete album survived restore")
				}
				return
			}
			result := followupTestMediaResult(t, w)
			requireStoreOK(t, result.err)
			w.preparedMedia(result)
			if len(w.queue) != 1 || w.queue[0].id != 101 || w.queue[0].preparing || len(w.queue[0].images) != 1 {
				t.Fatal("restore did not resume the already admitted album in its original slot")
			}
		})
	}
}

func TestAlbumTimerHonorsHardMaxWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{QueueCapacity: 1}}), ctx: ctx, cancel: cancel})
	defer cancel()
	w.initAlbums()
	key := albumKey{group: "album-hard-max", user: 7}
	album := &pendingAlbum{key: key, ownerID: 1, startedAt: time.Now().Add(-albumMaxWait + 50*time.Millisecond)}
	w.albums[key] = album
	w.scheduleAlbum(album)
	select {
	case event := <-w.albumEvents:
		if event.key != key || event.version != album.version {
			t.Fatalf("hard max event = %+v, album version = %d", event, album.version)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("album did not seal at hard max wait")
	}
	w.clearAlbums()
}

func TestAlbumTimerVersionFencesStaleReady(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{QueueCapacity: 1}}), ctx: ctx, cancel: cancel})
	w.initAlbums()
	key := albumKey{group: "album-timer", user: 7}
	album := &pendingAlbum{key: key, ownerID: 1, startedAt: time.Now()}
	w.albums[key] = album
	w.scheduleAlbum(album)
	stale := albumEvent{key: key, version: album.version}
	w.scheduleAlbum(album)
	w.sealAlbum(stale)
	if _, ok := w.albums[key]; !ok {
		t.Fatal("stale album timer sealed the current album")
	}
	w.clearAlbums()

	replacement := &pendingAlbum{key: key, ownerID: 2, startedAt: time.Now()}
	w.albums[key] = replacement
	w.scheduleAlbum(replacement)
	w.sealAlbum(stale)
	if _, ok := w.albums[key]; !ok {
		t.Fatal("stale timer from a previous album sealed its replacement")
	}
	w.clearAlbums()
}

func TestDocumentWithoutCaptionIsDownloadedAndDispatched(t *testing.T) {
	trace := filepath.Join(t.TempDir(), "rpc.trace")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	dataDir := t.TempDir()
	f, db, send := setupBridgeWithDataDir(t, dataDir)
	f.mu.Lock()
	f.files = map[string][]byte{"doc": []byte("document contents")}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	u := update(2, 11, "")
	u.Message.Document = &telegram.Document{FileID: "doc", FileName: "../report.txt"}
	u.Message.ReplyToMessage = &telegram.Message{Text: "earlier explanation"}
	send(u)
	waitInputDone(t, db, 2)
	files, err := filepath.Glob(filepath.Join(dataDir, "attachments", "inbox", "incoming-*", "report.txt"))
	if err != nil || len(files) != 1 {
		t.Fatal("document not retained inside attachment directory")
	}
	data, err := os.ReadFile(files[0])
	if err != nil || string(data) != "document contents" {
		t.Fatal("downloaded document changed")
	}
	input, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	text := string(input)
	pathAt := strings.Index(text, files[0])
	quoteAt := strings.Index(text, "earlier explanation")
	quoteEnd := strings.Index(text, replyContextEnd)
	if quoteAt < 0 || quoteEnd <= quoteAt || pathAt <= quoteEnd {
		t.Fatalf("OMP input lost the quoted context or attachment path: %q", text)
	}
	if strings.Contains(text, "Please inspect the attached file.") {
		t.Fatal("captionless document acquired a task instruction")
	}
}

func TestDocumentNamedLikeIncomingMetadataIsDispatched(t *testing.T) {
	for _, name := range []string{".owner.json", ".preparing"} {
		t.Run(name, func(t *testing.T) {
			dataDir := t.TempDir()
			f, db, send := setupBridgeWithDataDir(t, dataDir)
			f.mu.Lock()
			f.files = map[string][]byte{"doc": []byte("untrusted document")}
			f.mu.Unlock()
			send(update(1, 11, "/new "+t.TempDir()))
			waitBinding(t, db, 11)
			u := update(2, 11, "")
			u.Message.Document = &telegram.Document{FileID: "doc", FileName: name}
			send(u)
			waitFor(t, func() bool { return f.has(11, "Attachment saved at") })
			waitInputDone(t, db, 2)
			files, err := filepath.Glob(filepath.Join(dataDir, "attachments", "inbox", "incoming-*", "attachment-"+name))
			if err != nil || len(files) != 1 {
				t.Fatalf("attachment with reserved name not retained: %v, %v", files, err)
			}
			data, err := os.ReadFile(files[0])
			if err != nil || string(data) != "untrusted document" {
				t.Fatalf("downloaded document = %q, error %v", data, err)
			}
			ownerData, err := os.ReadFile(filepath.Join(filepath.Dir(files[0]), ".owner.json"))
			if err != nil {
				t.Fatal(err)
			}
			var owner media.IncomingOwner
			if err := json.Unmarshal(ownerData, &owner); err != nil || owner.SessionID == "" || owner.Workspace == "" {
				t.Fatalf("invalid owner metadata: %+v, %v", owner, err)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(files[0]), ".preparing")); !os.IsNotExist(err) {
				t.Fatalf("completed attachment retains preparation marker: %v", err)
			}
		})
	}
}

func TestUnauthorizedMediaIsNeverDownloaded(t *testing.T) {
	f, db, send := setupBridge(t)
	u := update(1, 11, "")
	u.Message.From.ID = 666
	u.Message.Document = &telegram.Document{FileID: "private", FileName: "secret.txt"}
	send(u)
	waitFor(t, func() bool {
		var state string
		_ = db.DB.QueryRow("SELECT state FROM inbox WHERE id=1").Scan(&state)
		return state == "ignored"
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fileRequests != 0 {
		t.Fatal("unauthorized file metadata requested")
	}
}

func TestStopCancelsPendingDownloadWithoutBlockingTopic(t *testing.T) {
	f, db, send := setupBridge(t)
	f.mu.Lock()
	f.files = map[string][]byte{"doc": []byte("data")}
	f.downloadGate = make(chan struct{})
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	u := update(2, 11, "")
	u.Message.Document = &telegram.Document{FileID: "doc", FileName: "file.txt"}
	send(u)
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.fileRequests == 1 })
	send(update(3, 11, "/stop"))
	waitInputDone(t, db, 3)
	var state string
	if err := db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state); err != nil || state != "cancelled" {
		t.Fatal("pending media was not cancelled")
	}
	send(update(4, 11, "after cancelled download"))
	waitFor(t, func() bool { return f.has(11, "answer: after cancelled download") })
}

func TestStopCancelsPendingAlbumDownload(t *testing.T) {
	f, db, send := setupBridge(t)
	data := testPNG(t)
	f.mu.Lock()
	f.files = map[string][]byte{"photo": data}
	f.downloadGate = make(chan struct{})
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	member := update(2, 11, "")
	member.Message.MediaGroupID = "stop-album"
	member.Message.Photo = []telegram.PhotoSize{{FileID: "photo", Width: 8, Height: 8, FileSize: int64(len(data))}}
	send(member)
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.fileRequests == 1 })
	send(update(3, 11, "/stop"))
	waitInputDone(t, db, 3)
	var state string
	if err := db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("pending album state = %q, error %v", state, err)
	}
	late := update(4, 11, "")
	late.Message.MediaGroupID = "stop-album"
	late.Message.Photo = member.Message.Photo
	send(late)
	waitFor(t, func() bool {
		var lateState string
		return db.DB.QueryRow("SELECT state FROM inbox WHERE id=4").Scan(&lateState) == nil && lateState == "cancelled"
	})
	f.mu.Lock()
	requests := f.fileRequests
	f.mu.Unlock()
	if requests != 1 {
		t.Fatalf("suppressed album member triggered download: %d", requests)
	}
}

func TestStopCancelsActiveAndQueuedAlbums(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	queueReady(t, w, command)
	command("active task")
	w.dispatch()
	active := w.active
	if active == 0 || !w.busy {
		t.Fatal("active task did not start")
	}
	accept := func(id int64, message *telegram.Message) {
		t.Helper()
		raw, err := json.Marshal(telegram.Update{UpdateID: id, Message: message})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.b.db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: message})
	}
	member := update(3, 11, "")
	member.Message.MediaGroupID = "stop-queued-album"
	member.Message.Photo = []telegram.PhotoSize{{FileID: "photo", FileSize: 1}}
	accept(3, member.Message)
	accept(4, update(4, 11, "/followup queued after album").Message)
	if len(w.queue) != 2 || len(w.albums) != 1 {
		t.Fatalf("queued stop fixture = queue:%+v albums:%+v", w.queue, w.albums)
	}
	w.stop()
	if active != w.active || !w.busy || len(w.queue) != 0 || len(w.albums) != 0 {
		t.Fatalf("stop changed active task or retained queued album: active=%d/%d busy=%t queue=%+v albums=%+v", w.active, active, w.busy, w.queue, w.albums)
	}
	for _, id := range []int64{3, 4} {
		var state string
		if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state); err != nil || state != "cancelled" {
			t.Fatalf("stopped queued input %d state = %q, error %v", id, state, err)
		}
	}
}

func TestHostToolQueuesImageAndDocumentWithoutCrossingTopics(t *testing.T) {
	for _, kind := range []string{"photo", "document"} {
		t.Run(kind, func(t *testing.T) {
			f, db, send := setupBridge(t)
			send(update(1, 11, "/new "+t.TempDir()))
			waitBinding(t, db, 11)
			binding, _ := db.Binding(99, -10, 11)
			name := "report.txt"
			content := []byte("report data")
			if kind == "photo" {
				name = "image.png"
				content = testPNG(t)
			}
			if err := os.WriteFile(filepath.Join(binding.Workspace, name), content, 0600); err != nil {
				t.Fatal(err)
			}
			send(update(2, 11, "send-attachment "+kind+" "+name))
			waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.uploads) == 1 })
			f.mu.Lock()
			upload := f.uploads[0]
			f.mu.Unlock()
			if upload.Kind != kind || upload.Thread != "11" || upload.Name != name || !bytes.Equal(upload.Data, content) {
				t.Fatal("attachment delivery changed file or destination")
			}
			waitFor(t, func() bool { return f.has(11, "attachment accepted") })
			var pending int
			waitFor(t, func() bool {
				_ = db.DB.QueryRow("SELECT count(*) FROM outbox WHERE kind=? AND state='done'", kind).Scan(&pending)
				return pending == 1
			})
		})
	}
}

func TestHostToolRejectsFilesOutsideWorkspace(t *testing.T) {
	f, db, send := setupBridge(t)
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	send(update(2, 11, "send-attachment document "+outside))
	waitFor(t, func() bool { return f.has(11, "attachment rejected") })
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.uploads) != 0 {
		t.Fatal("outside file was uploaded")
	}
}

func TestObsoleteHostAttachmentCannotReachNewGeneration(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	if w.client == nil {
		t.Fatal("worker did not start")
	}
	staged := filepath.Join(t.TempDir(), "snapshot")
	if err := os.WriteFile(staged, []byte("old bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	oldGeneration := w.binding.Generation
	w.binding.Generation++
	cancelled := false
	w.hostRequests["reused-id"] = func() { cancelled = true }
	w.preparedSend(sendResult{id: "reused-id", generation: oldGeneration, client: w.client, file: media.File{Path: staged, Name: "old.txt", Kind: "document"}})
	var count int
	if err := w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE kind != 'text'").Scan(&count); err != nil || count != 0 {
		t.Fatal("obsolete attachment was queued")
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatal("obsolete snapshot was retained")
	}
	if cancelled {
		t.Fatal("old result cancelled a new request with the same ID")
	}
}

func TestHostResultWriteFailureMarksTaskUncertainAndReleasesRuntime(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	client := w.client
	const taskID int64 = 99
	if err := w.b.db.Accept(taskID, []byte(`{"update_id":99}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.Mark(taskID, "submitted"); err != nil {
		t.Fatal(err)
	}
	w.active, w.busy = taskID, true
	w.stream.WriteString("partial answer")
	cancelled := false
	w.hostRequests = map[string]context.CancelFunc{"pending": func() { cancelled = true }}
	_ = client.Close()

	w.hostSend(rpcEvent{ID: "failed-result", ToolName: "unsupported"})
	if w.client != nil || w.runtime != runtimeReleased || !w.binding.Running || w.active != 0 || w.busy {
		t.Fatal("failed host result left its runtime or task active")
	}
	if !cancelled || len(w.hostRequests) != 0 {
		t.Fatal("failed host result retained pending host tool work")
	}
	var state, text string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", taskID).Scan(&state); err != nil || state != "uncertain" {
		t.Fatalf("host result failure task state = %q, error %v", state, err)
	}
	if err := w.b.db.DB.QueryRow("SELECT text FROM outbox WHERE inbox_id=? ORDER BY id DESC LIMIT 1", taskID).Scan(&text); err != nil || !strings.Contains(text, "outcome is uncertain") {
		t.Fatalf("host result failure notice = %q, error %v", text, err)
	}

	command("/name lazy resumed")
	if w.client == nil || w.client.ID() == client.ID() || w.runtime != runtimeConnected {
		t.Fatal("next operation did not lazily resume after the failed host result")
	}
}

func TestDatabaseCleanupRemovesOnlyOwnedSnapshots(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	spool := filepath.Join(dir, "attachments", "outbox")
	if err = os.MkdirAll(spool, 0700); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(spool, "attachment-retained")
	missing := filepath.Join(spool, "attachment-missing")
	outside := filepath.Join(t.TempDir(), "outside")
	for _, path := range []string{snapshot, missing, outside} {
		if path != missing {
			if err = os.WriteFile(path, []byte("attachment"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err = db.EnqueueAttachment(1, 2, "document", path, "file", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{1, 2, 3} {
		if err = db.MarkOutput(id, "sending"); err != nil {
			t.Fatal(err)
		}
		if err = db.MarkOutput(id, "done"); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().AddDate(0, 0, -91).Unix()
	if _, err = db.DB.Exec("UPDATE outbox SET created_at=?,updated_at=?", old, old); err != nil {
		t.Fatal(err)
	}
	result, err := db.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	if err != nil || result.Outbox != 3 {
		t.Fatalf("cleanup result = %+v, error %v", result, err)
	}
	for _, path := range result.AttachmentPaths {
		removeOutboxSnapshot(spool, path)
	}
	if _, err = os.Stat(snapshot); !os.IsNotExist(err) {
		t.Fatalf("owned snapshot remained: %v", err)
	}
	if _, err = os.Stat(outside); err != nil {
		t.Fatalf("outside path was removed: %v", err)
	}
}

func TestDatabaseCleanupReconcilesOrphanedSnapshots(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	spool := filepath.Join(dir, "attachments", "outbox")
	if err = os.MkdirAll(spool, 0700); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(spool, "attachment-orphan")
	referenced := filepath.Join(spool, "attachment-referenced")
	recent := filepath.Join(spool, "attachment-recent")
	unrelated := filepath.Join(spool, "keep")
	for _, path := range []string{orphan, referenced, recent, unrelated} {
		if err = os.WriteFile(path, []byte("attachment"), 0400); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().AddDate(0, 0, -91)
	for _, path := range []string{orphan, referenced, unrelated} {
		if err = os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.EnqueueAttachment(1, 2, "document", referenced, "file", ""); err != nil {
		t.Fatal(err)
	}
	b := testBridge(t, &Bridge{cfg: config.Config{DataDir: dir}, db: db})
	b.reconcileOutboxSnapshots(context.Background(), time.Now().AddDate(0, 0, -90))
	if _, err = os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan snapshot remained: %v", err)
	}
	for _, path := range []string{referenced, recent, unrelated} {
		if _, err = os.Stat(path); err != nil {
			t.Fatalf("retained snapshot %q: %v", path, err)
		}
	}
}
func TestDatabaseCleanupExpiresSettledIncomingOnly(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", "[]")
	b := testBridge(t, &Bridge{cfg: config.Config{DataDir: dir, OMP: binary, DatabaseRetentionDays: 90}, db: db, bot: telegram.User{ID: 99}, resumeSlots: make(chan struct{}, 2)})
	inbox := filepath.Join(dir, "attachments", "inbox")
	active := filepath.Join(inbox, "incoming-active")
	expired := filepath.Join(inbox, "incoming-expired")
	for _, path := range []string{active, expired} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	sessionWorkspace := t.TempDir()
	if err := media.WriteIncomingOwner(dir, expired, media.IncomingOwner{SessionID: "session-gone", Workspace: sessionWorkspace}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().AddDate(0, 0, -91)
	for _, path := range []string{active, expired} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	workspaceIncoming := filepath.Join(t.TempDir(), ".telegram", "incoming")
	if err := os.MkdirAll(workspaceIncoming, 0700); err != nil {
		t.Fatal(err)
	}
	legacyFile := filepath.Join(workspaceIncoming, "legacy.txt")
	if err := os.WriteFile(legacyFile, []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	b.retainIncoming(active)
	b.cleanupDatabase(context.Background())
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatalf("expired incoming directory remains: %v", err)
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("active incoming directory was removed: %v", err)
	}
	b.finishIncoming(active, nil)
	info, err := os.Stat(active)
	if err != nil || info.ModTime().Before(time.Now().AddDate(0, 0, -90)) {
		t.Fatalf("settlement did not refresh incoming retention age: %v, %v", info, err)
	}
	b.cleanupDatabase(context.Background())
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("recently settled incoming directory was removed: %v", err)
	}
	if _, err := os.Stat(legacyFile); err != nil {
		t.Fatalf("legacy workspace attachment was removed: %v", err)
	}
	disabled := filepath.Join(inbox, "incoming-retention-disabled")
	if err := os.MkdirAll(disabled, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(disabled, old, old); err != nil {
		t.Fatal(err)
	}
	b.cfg.DatabaseRetentionDays = 0
	b.cleanupDatabase(context.Background())
	if _, err := os.Stat(disabled); err != nil {
		t.Fatalf("zero retention removed incoming data: %v", err)
	}
}

func TestDatabaseCleanupUsesOwnerSessionActivityAndBatchesByWorkspace(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workspaceA, workspaceB := t.TempDir(), t.TempDir()
	cutoff := time.Now().AddDate(0, 0, -90)
	old := cutoff.Add(-time.Hour)
	sessions := []resumeFixtureSession{
		{ID: "stale-session", CWD: workspaceA, UpdatedAt: cutoff.Add(-time.Hour).Format(time.RFC3339Nano)},
		{ID: "recent-session", CWD: workspaceA, UpdatedAt: cutoff.Add(time.Hour).Format(time.RFC3339Nano)},
		{ID: "boundary-session", CWD: workspaceA, UpdatedAt: cutoff.Format(time.RFC3339Nano)},
		{ID: "invalid-time-session", CWD: workspaceA, UpdatedAt: "not-a-time"},
		{ID: "active-session", CWD: workspaceA, UpdatedAt: cutoff.Add(-time.Hour).Format(time.RFC3339Nano)},
	}
	fixture, err := json.Marshal(sessions)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(fixture))
	tracePath := filepath.Join(t.TempDir(), "session-list-calls")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_TRACE", tracePath)
	b := testBridge(t, &Bridge{cfg: config.Config{DataDir: dataDir, OMP: binary}, db: db, bot: telegram.User{ID: 99}, resumeSlots: make(chan struct{}, 2)})
	b.sessionClaims = map[string]sessionClaim{
		filepath.Join(workspaceA, "active.jsonl"): {owner: &worker{}, id: "active-session"},
	}
	inbox := filepath.Join(dataDir, "attachments", "inbox")
	addIncoming := func(name, sessionID, workspace string, modified time.Time, withOwner bool) string {
		t.Helper()
		path := filepath.Join(inbox, "incoming-"+name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if withOwner {
			if err := media.WriteIncomingOwner(dataDir, path, media.IncomingOwner{SessionID: sessionID, Workspace: workspace}); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
		return path
	}
	paths := map[string]string{
		"stale":       addIncoming("stale", "stale-session", workspaceA, old, true),
		"recent":      addIncoming("recent", "recent-session", workspaceA, old, true),
		"boundary":    addIncoming("boundary", "boundary-session", workspaceA, old, true),
		"invalid":     addIncoming("invalid", "invalid-time-session", workspaceA, old, true),
		"active":      addIncoming("active", "active-session", workspaceA, old, true),
		"legacy":      addIncoming("legacy", "", "", old, false),
		"missing-one": addIncoming("missing-one", "missing-one", workspaceB, old, true),
		"missing-two": addIncoming("missing-two", "missing-two", workspaceB, old, true),
		"pending":     addIncoming("pending", "resume-pending", workspaceB, old, true),
		"fresh":       addIncoming("fresh", "fresh-missing", workspaceB, time.Now(), true),
	}
	corrupt := addIncoming("corrupt", "", "", old, false)
	if err := os.WriteFile(filepath.Join(corrupt, ".owner.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(corrupt, old, old); err != nil {
		t.Fatal(err)
	}
	paths["corrupt"] = corrupt
	intent := store.StartIntent{Bot: 99, Chat: -10, Thread: 42, Kind: "resume", Workspace: workspaceB, Session: "resume-pending", Generation: 1}
	if err := db.PrepareStart(store.Binding{Bot: 99, Chat: -10, Thread: 42}, intent); err != nil {
		t.Fatal(err)
	}
	pendingStarts, err := db.PendingStarts(99)
	if err != nil || len(pendingStarts) != 1 || pendingStarts[0] != intent {
		t.Fatalf("pending resume intents = %+v, error %v", pendingStarts, err)
	}
	removed, err := b.cleanupIncomingAttachments(context.Background(), cutoff)
	if err != nil || removed != 3 {
		var removedDirs []string
		for name, path := range paths {
			if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
				removedDirs = append(removedDirs, name)
			}
		}
		t.Fatalf("cleanup removed %d directories %v, error %v; want only stale and missing-session owners", removed, removedDirs, err)
	}
	for _, name := range []string{"stale", "missing-one", "missing-two"} {
		if _, err := os.Stat(paths[name]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("eligible attachment %q remains: %v", name, err)
		}
	}
	for _, name := range []string{"recent", "boundary", "invalid", "active", "legacy", "corrupt", "pending", "fresh"} {
		if _, err := os.Stat(paths[name]); err != nil {
			t.Fatalf("conservatively retained attachment %q is missing: %v", name, err)
		}
	}
	calls, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int)
	for _, workspace := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		counts[workspace]++
	}
	if len(counts) != 2 || counts[workspaceA] != 1 || counts[workspaceB] != 1 {
		t.Fatalf("session/list process counts per workspace = %v", counts)
	}

	failedWorkspace := t.TempDir()
	failed := addIncoming("list-failed", "unknown-session", failedWorkspace, old, true)
	b.cfg.OMP = filepath.Join(t.TempDir(), "missing-omp")
	if removed, err = b.cleanupIncomingAttachments(context.Background(), cutoff); err != nil || removed != 0 {
		t.Fatalf("failed session lookup removed %d directories, error %v", removed, err)
	}
	if _, err := os.Stat(failed); err != nil {
		t.Fatalf("attachment survived an unavailable session list incorrectly: %v", err)
	}
}

func TestIncomingCleanupDoesNotDeleteDuringConcurrentResume(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	cutoff := time.Now().AddDate(0, 0, -90)
	sessionID := "abcdef01-1234-5678-90ab-cdef12345678"
	fixture, err := json.Marshal([]resumeFixtureSession{{ID: sessionID, CWD: workspace, UpdatedAt: cutoff.Add(-time.Hour).Format(time.RFC3339Nano)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(fixture))
	gate, release := filepath.Join(t.TempDir(), "gate"), filepath.Join(t.TempDir(), "release")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_GATE", gate)
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_RELEASE", release)
	b := testBridge(t, &Bridge{cfg: config.Config{DataDir: dataDir, OMP: binary}, db: db, bot: telegram.User{ID: 99}, resumeSlots: make(chan struct{}, 2)})
	directory := filepath.Join(dataDir, "attachments", "inbox", "incoming-race")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := media.WriteIncomingOwner(dataDir, directory, media.IncomingOwner{SessionID: sessionID, Workspace: workspace}); err != nil {
		t.Fatal(err)
	}
	old := cutoff.Add(-time.Hour)
	if err := os.Chtimes(directory, old, old); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := b.cleanupIncomingAttachments(ctx, cutoff)
		finished <- err
	}()
	waitFor(t, func() bool { _, err := os.Stat(gate); return err == nil })
	previous := store.Binding{Bot: 99, Chat: -10, Thread: 42}
	intent := store.StartIntent{Bot: 99, Chat: -10, Thread: 42, Kind: "resume", Workspace: workspace, Session: sessionID, Generation: 1}
	b.sessionMu.Lock()
	err = db.PrepareStart(previous, intent)
	b.sessionMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, []byte("continue"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); err != nil {
		t.Fatalf("incoming attachment deleted after resume intent committed: %v", err)
	}
}

func TestIncomingCleanupDeadlineStopsBeforeNextWorkspace(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gate, release := filepath.Join(t.TempDir(), "gate"), filepath.Join(t.TempDir(), "release")
	trace := filepath.Join(t.TempDir(), "session-list-calls")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_GATE", gate)
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_RELEASE", release)
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_TRACE", trace)
	b := testBridge(t, &Bridge{cfg: config.Config{DataDir: dataDir, OMP: binary}, db: db, bot: telegram.User{ID: 99}, resumeSlots: make(chan struct{}, 2)})
	cutoff := time.Now().AddDate(0, 0, -90)
	for _, name := range []string{"a", "b"} {
		workspace := t.TempDir()
		directory := filepath.Join(dataDir, "attachments", "inbox", "incoming-"+name)
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := media.WriteIncomingOwner(dataDir, directory, media.IncomingOwner{SessionID: "missing-" + name, Workspace: workspace}); err != nil {
			t.Fatal(err)
		}
		old := cutoff.Add(-time.Hour)
		if err := os.Chtimes(directory, old, old); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	removed, err := b.cleanupIncomingAttachments(ctx, cutoff)
	if removed != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired cleanup = %d, %v; want no deletions and shared deadline", removed, err)
	}
	if _, err := os.Stat(gate); err != nil {
		t.Fatalf("session/list never reached the blocked workspace: %v", err)
	}
	data, err := os.ReadFile(trace)
	if err != nil || len(strings.Split(strings.TrimSpace(string(data)), "\n")) != 1 {
		t.Fatalf("expected one session/list subprocess before budget expires: %q, %v", data, err)
	}
	for _, name := range []string{"a", "b"} {
		if _, err := os.Stat(filepath.Join(dataDir, "attachments", "inbox", "incoming-"+name)); err != nil {
			t.Fatalf("cleanup deleted attachment with unverified session: %v", err)
		}
	}
}

func TestFullQueueRejectsAttachmentBeforePreparation(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	command("/new " + t.TempDir())
	command("accepted task")
	acceptedID := w.queue[0].id
	u := update(3, 11, "")
	u.Message.Caption = "rejected attachment"
	u.Message.Document = &telegram.Document{FileID: "rejected", FileName: "rejected.txt", MimeType: "text/plain", FileSize: 4}
	f.files = map[string][]byte{"rejected": []byte("data")}
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.Accept(u.UpdateID, raw); err != nil {
		t.Fatal(err)
	}
	w.handle(incoming{id: u.UpdateID, msg: u.Message})
	if len(w.queue) != 1 || w.queue[0].id != acceptedID {
		t.Fatal("rejected attachment was admitted beyond queue capacity")
	}
	w.background.Wait()
	f.mu.Lock()
	requests := f.fileRequests
	f.mu.Unlock()
	if requests != 0 {
		t.Fatal("rejected attachment triggered Telegram file access")
	}
	w.dispatch()
	drainWatchdogEvents(t, w)
	w.dispatch()
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", u.UpdateID).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("rejected attachment state=%q err=%v", state, err)
	}
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", acceptedID).Scan(&state); err != nil || state != "done" {
		t.Fatalf("accepted task did not complete: state=%q err=%v", state, err)
	}
}

func setupActiveHostAttachment(t *testing.T) (*worker, sendResult) {
	t.Helper()
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.DataDir = t.TempDir()
	command("/new " + t.TempDir())
	const taskID int64 = 99
	if err := w.b.db.Accept(taskID, []byte(`{"update_id":99}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.Mark(taskID, "submitted"); err != nil {
		t.Fatal(err)
	}
	w.active, w.busy, w.owner = taskID, true, 7
	w.turn++
	if err := os.WriteFile(filepath.Join(w.binding.Workspace, "artifact.txt"), []byte("attachment"), 0600); err != nil {
		t.Fatal(err)
	}
	event, err := json.Marshal(rpcEvent{
		Type:      "host_tool_call",
		ID:        "pending-attachment",
		ToolName:  "telegram_send",
		Arguments: json.RawMessage(`{"path":"artifact.txt","kind":"document","caption":"late"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	w.event(event)
	if _, ok := w.hostRequests["pending-attachment"]; !ok {
		t.Fatal("host tool request was not registered")
	}
	select {
	case result := <-w.sendResults:
		if result.err != nil || result.file.Path == "" {
			t.Fatalf("attachment snapshot failed: %+v", result)
		}
		return w, result
	case <-time.After(5 * time.Second):
		t.Fatal("attachment snapshot did not complete")
		return nil, sendResult{}
	}
}

func observeHostRequestCancel(t *testing.T, w *worker, id string) *bool {
	t.Helper()
	cancel, ok := w.hostRequests[id]
	if !ok {
		t.Fatalf("host request %q is not pending", id)
	}
	cancelled := false
	w.hostRequests[id] = func() {
		cancelled = true
		cancel()
	}
	return &cancelled
}

func assertLateHostAttachmentIgnored(t *testing.T, w *worker, result sendResult) {
	t.Helper()
	w.preparedSend(result)
	var count int
	if err := w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE kind != 'text'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("late host result queued %d attachments, error %v", count, err)
	}
	if _, err := os.Stat(result.file.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ignored host snapshot remains: %v", err)
	}
}

func TestAbortCancelsPendingHostAttachment(t *testing.T) {
	w, result := setupActiveHostAttachment(t)
	taskID := w.active
	cancelled := observeHostRequestCancel(t, w, result.id)
	w.event([]byte(`{"type":"agent_end","messages":[{"role":"assistant","stopReason":"aborted","errorMessage":"Request was aborted"}]}`))
	if !*cancelled || len(w.hostRequests) != 0 {
		t.Fatal("normal abort retained pending host tool work")
	}
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", taskID).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("aborted task state = %q, error %v", state, err)
	}
	assertLateHostAttachmentIgnored(t, w, result)
}

func TestCompletedTaskCancelsPendingHostAttachment(t *testing.T) {
	w, result := setupActiveHostAttachment(t)
	taskID := w.active
	cancelled := observeHostRequestCancel(t, w, result.id)
	w.event([]byte(`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"completed"}]}]}`))
	awaitReplyStatus(t, w)
	if !*cancelled || len(w.hostRequests) != 0 {
		t.Fatal("completed task retained pending host tool work")
	}
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", taskID).Scan(&state); err != nil || state != "done" {
		t.Fatalf("completed task state = %q, error %v", state, err)
	}
	assertLateHostAttachmentIgnored(t, w, result)
}

func TestUncertainAbortDoesNotLeakHostRequest(t *testing.T) {
	order, _ := fixtureRPCControlFiles(t, "abort")
	w, result := setupActiveHostAttachment(t)
	taskID := w.active
	cancelled := observeHostRequestCancel(t, w, result.id)
	client := w.client
	w.beginControlOperation(controlAbort)
	w.startOperation("abort", client, func(ctx context.Context) (json.RawMessage, error) {
		callCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return client.Call(callCtx, "abort", nil)
	}, 0, "Abort requested.")
	waitFixtureRPCOrder(t, order, "abort")
	abort := waitOperation(t, w)
	if !errors.Is(abort.err, context.DeadlineExceeded) {
		t.Fatalf("held abort error = %v, want deadline exceeded", abort.err)
	}
	w.operationReturned(abort)
	if !*cancelled || len(w.hostRequests) != 0 {
		t.Fatal("uncertain abort retained pending host tool work")
	}
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", taskID).Scan(&state); err != nil || state != "uncertain" {
		t.Fatalf("uncertain task state = %q, error %v", state, err)
	}
	assertLateHostAttachmentIgnored(t, w, result)
}

func TestFailedAttachmentDeliveryRemovesSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response *fakeHTTPResponse
		err      error
		state    store.OutboxState
	}{
		{
			name:     "definite",
			response: &fakeHTTPResponse{status: http.StatusBadRequest, body: `{"ok":false,"error_code":400,"description":"Bad Request: rejected"}`},
			state:    store.OutboxFailed,
		},
		{
			name:  "uncertain",
			err:   errors.New("attachment transport failed"),
			state: store.OutboxUncertain,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := store.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			spool := filepath.Join(dir, "attachments", "outbox")
			if err = os.MkdirAll(spool, 0700); err != nil {
				t.Fatal(err)
			}
			snapshot := filepath.Join(spool, "attachment-test")
			if err = os.WriteFile(snapshot, []byte("sensitive attachment"), 0600); err != nil {
				t.Fatal(err)
			}
			if err = db.EnqueueAttachment(-10, 11, "document", snapshot, "artifact.txt", ""); err != nil {
				t.Fatal(err)
			}
			var outputID int64
			if err = db.DB.QueryRow("SELECT id FROM outbox WHERE path=?", snapshot).Scan(&outputID); err != nil {
				t.Fatal(err)
			}

			fake := &fakeHTTP{attachmentResponse: tc.response, attachmentError: tc.err}
			previous := http.DefaultTransport
			http.DefaultTransport = fake
			t.Cleanup(func() { http.DefaultTransport = previous })
			b := testBridge(t, &Bridge{cfg: config.Config{DataDir: dir, DatabaseRetentionDays: 0}, db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- b.deliver(ctx) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()

			waitFor(t, func() bool {
				var state string
				if err := db.DB.QueryRow("SELECT state FROM outbox WHERE id=?", outputID).Scan(&state); err != nil || state != string(tc.state) {
					return false
				}
				_, err := os.Stat(snapshot)
				return errors.Is(err, os.ErrNotExist)
			})
		})
	}
}

func TestAttachmentDeliveryDoesNotDeleteOutsideSpool(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	source := filepath.Join(t.TempDir(), "source.txt")
	content := []byte("outside the private spool")
	if err = os.WriteFile(source, content, 0600); err != nil {
		t.Fatal(err)
	}
	if err = db.EnqueueAttachment(-10, 11, "document", source, filepath.Base(source), ""); err != nil {
		t.Fatal(err)
	}

	previous := http.DefaultTransport
	http.DefaultTransport = &fakeHTTP{}
	t.Cleanup(func() { http.DefaultTransport = previous })
	b := testBridge(t, &Bridge{cfg: config.Config{DataDir: dataDir}, db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.deliver(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	var state string
	waitFor(t, func() bool {
		return db.DB.QueryRow("SELECT state FROM outbox WHERE path=?", source).Scan(&state) == nil && state == string(store.OutboxDone)
	})
	if got, err := os.ReadFile(source); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("out-of-spool source changed or disappeared: data=%q, error=%v", got, err)
	}
}

func pendingSteerAttachment(t *testing.T, downloadErr error) (*worker, mediaResult, previewResult) {
	t.Helper()
	t.Setenv("OMP_TELEGRAM_FIXTURE_PENDING_STEER", "executing")
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	w.b.cfg.ProgressMode = "summary"
	w.previewResult = make(chan previewResult, 1)
	f.files = map[string][]byte{"note": []byte("retained attachment")}
	f.downloadErr = downloadErr
	command("/new " + t.TempDir())
	command("wait")
	w.dispatch()
	waitSteerRootStart(t, w)
	w.operationReturned(waitOperation(t, w))
	command("correction")
	drainWatchdogEvents(t, w)
	u := update(4, 11, "")
	u.Message.Document = &telegram.Document{FileID: "note", FileName: "note.txt"}
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.Accept(4, raw); err != nil {
		t.Fatal(err)
	}
	w.handle(incoming{id: 4, msg: u.Message})
	acceptWorkerInput(t, w, 5, "/followup later")
	var prepared mediaResult
	select {
	case prepared = <-w.mediaResults:
	case <-time.After(5 * time.Second):
		t.Fatal("attachment preparation did not finish")
	}
	deliverReplies(t, w)
	allowInitialProgress(w)
	w.flushPreview()
	var preview previewResult
	select {
	case preview = <-w.previewResult:
		if preview.err != nil {
			t.Fatal(preview.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("progress request did not finish")
	}
	// Delay actor consumption of both results until Stop has retired the process.
	w.stopActiveTask()
	w.dispatch()
	if w.client != nil || !w.finishing || !w.queue[0].preparing {
		t.Fatal("Stop did not leave attachment preparation waiting on progress cleanup")
	}
	return w, prepared, preview
}

func TestSteeredStopPreservesAttachmentPreparation(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := "success"
		var downloadErr error
		if failed {
			name = "download failure"
			downloadErr = errors.New("download failed")
		}
		t.Run(name, func(t *testing.T) {
			w, result, preview := pendingSteerAttachment(t, downloadErr)
			if (result.err != nil) != failed {
				t.Fatalf("unexpected preparation outcome: %v", result.err)
			}
			w.preparedMedia(result)
			if failed {
				if steerInboxState(t, w, 4) != "failed" || len(w.queue) != 1 || w.queue[0].id != 5 {
					t.Fatal("failed attachment blocked the preserved follow-up")
				}
			} else {
				if w.queue[0].preparing {
					t.Fatal("released client discarded valid attachment preparation")
				}
				data, err := os.ReadFile(filepath.Join(result.input.Directory, "note.txt"))
				if err != nil || string(data) != "retained attachment" {
					t.Fatalf("preserved attachment lost its file: data=%q err=%v", data, err)
				}
			}
			w.previewFinished(preview)
			if !failed {
				w.dispatch()
				nativeUntil(t, w, func() bool { return w.active == 4 })
				waitSteerWorker(t, w, func() bool { return !w.taskActive() })
				if steerInboxState(t, w, 4) != "done" {
					t.Fatal("prepared attachment did not complete")
				}
			}
			w.dispatch()
			nativeUntil(t, w, func() bool { return w.active == 5 })
			waitSteerWorker(t, w, func() bool { return !w.taskActive() })
			if steerInboxState(t, w, 5) != "done" {
				t.Fatal("subsequent follow-up did not complete")
			}
		})
	}
}

func TestReleasedRuntimeRejectsObsoleteAttachmentResults(t *testing.T) {
	for _, obsolete := range []string{"cancelled", "old generation"} {
		t.Run(obsolete, func(t *testing.T) {
			w, result, preview := pendingSteerAttachment(t, nil)
			if obsolete == "cancelled" {
				w.cancelQueuedTask(4)
			} else {
				result.generation--
			}
			w.preparedMedia(result)
			if _, err := os.Stat(result.input.Directory); !os.IsNotExist(err) {
				t.Fatalf("obsolete attachment was retained: %v", err)
			}
			if obsolete == "old generation" {
				if !w.queue[0].preparing || steerInboxState(t, w, 4) != "pending" {
					t.Fatal("old generation changed the current attachment task")
				}
				w.cancelQueuedTask(4)
			}
			if len(w.queue) != 1 || w.queue[0].id != 5 || steerInboxState(t, w, 4) != "cancelled" {
				t.Fatal("late preparation revived a cancelled attachment")
			}
			w.previewFinished(preview)
		})
	}
}

func TestMediaPreparationErrorKeepsExternalDetailsUnchanged(t *testing.T) {
	for _, external := range []string{
		"Telegram: cannot read downloaded attachment at /Workspace/on (中文)",
		"cannot read downloaded attachment",
		"cannot save incoming attachment session owner",
	} {
		if got := mediaPreparationError("zh", errors.New(external)); got != external {
			t.Fatalf("native attachment failure was translated: %q", got)
		}
	}
	for _, scenario := range []struct {
		err              error
		english, chinese string
	}{
		{media.ErrAlbumNoAttachments, "album has no attachments", "相册没有附件"},
		{media.ErrUnsupportedAlbumMember, "album member is not a photo, video or document", "相册项目不是照片, 视频或文档"},
		{media.ErrCannotOpenIncomingAttachmentDirectory, "cannot open incoming attachment directory", "无法打开传入附件目录"},
		{media.ErrCannotCreateAttachmentDirectory, "cannot create attachment directory", "无法创建附件目录"},
		{media.ErrCannotOpenAttachmentDirectory, "cannot open attachment directory", "无法打开附件目录"},
		{media.ErrCannotMarkAttachmentDirectory, "cannot mark attachment directory", "无法标记附件目录"},
		{media.ErrCannotPersistAttachmentPreparationMarker, "cannot persist attachment preparation marker", "无法持久化附件准备标记"},
		{media.ErrAttachmentMissingFileIDExceedsMBDownloadLimit, "attachment is missing a file ID or exceeds the 20 MB download limit", "附件缺少文件 ID 或超过 20 MB 下载限制"},
		{media.ErrCannotReadDownloadedAttachment, "cannot read downloaded attachment", "无法读取已下载的附件"},
		{media.ErrCannotSaveIncomingAttachmentSessionOwner, "cannot save incoming attachment session owner", "无法保存传入附件的会话归属."},
	} {
		if scenario.err.Error() != scenario.english {
			t.Fatalf("media sentinel changed English text: %v", scenario.err)
		}
		if got := mediaPreparationError("en", scenario.err); got != scenario.english {
			t.Fatalf("English attachment failure = %q, want %q", got, scenario.english)
		}
		for _, err := range []error{scenario.err, errors.Join(errors.New("preparation failed"), scenario.err)} {
			if got := mediaPreparationError("zh", err); got != scenario.chinese {
				t.Fatalf("Chinese attachment failure = %q, want %q", got, scenario.chinese)
			}
		}
	}
}

func TestQueuedAlbumFallbackTracksGlobalLanguage(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	command("/new " + t.TempDir())
	message := update(500, 11, "").Message
	message.MediaGroupID = "language-album"
	message.Photo = []telegram.PhotoSize{{FileID: "queued-photo", Width: 1, Height: 1}}
	if err := w.b.db.Accept(500, []byte(`{"update_id":500}`)); err != nil {
		t.Fatal(err)
	}
	w.collectAlbum(incoming{id: 500, msg: message})
	if len(w.queue) != 1 || queueTaskText(w.b.language(), w.queue[0]) != "Queued album" {
		t.Fatal("album was not queued with the English fallback")
	}
	command("/lang zh")
	if got := queueTaskText(w.b.language(), w.queue[0]); got != "排队中的相册" {
		t.Fatalf("queued album retained its old language: %q", got)
	}
	command("/lang en")
	if got := queueTaskText(w.b.language(), w.queue[0]); got != "Queued album" {
		t.Fatalf("queued album did not switch back to English: %q", got)
	}
	if !w.cancelQueuedTask(500) {
		t.Fatal("queued album could not be canceled")
	}
}
