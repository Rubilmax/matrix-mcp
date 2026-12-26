package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	uploadLifetime = 15 * time.Minute
	// maxUploadsHeld limits the memory used by files waiting to be sent.
	maxUploadsHeld = 2 * maxUploadBytes
	maxUploadLinks = 100
)

type uploadState int

const (
	uploadWaiting uploadState = iota
	uploadReceiving
	uploadStored
)

// An owner is unique to an account runtime, including across device replacements.
type uploadOwner struct {
	identity matrixIdentity
	closed   bool // guarded by the uploads mutex
}

type upload struct {
	owner    *uploadOwner
	state    uploadState
	reserved int64
	data     []byte
	filename string
	mime     string
	sent     bool
	expires  time.Time
	expiry   *time.Timer
}

// uploads holds files that clients send over plain HTTP for a later send_file
// call. A file on the client's computer can't be fetched from here, and passing
// it as base64 makes the model write out every byte. Files stay in memory only,
// so decrypted attachments never reach the disk. The zero value is ready to use.
type uploads struct {
	mu    sync.Mutex
	files map[string]*upload
	held  int64
}

// create returns the ID of a new upload link. The ID is random and is the only
// permission needed to store one file; it can't be used to read anything.
func (u *uploads) create(owner *uploadOwner) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if owner != nil && owner.closed {
		return "", errors.New("uploads are unavailable for this Matrix session")
	}
	u.dropSent(func() bool { return len(u.files) < maxUploadLinks })
	if len(u.files) >= maxUploadLinks {
		return "", errors.New("too many open upload links; wait a few minutes for older ones to expire")
	}
	if u.files == nil {
		u.files = map[string]*upload{}
	}
	id := randomToken()
	u.files[id] = &upload{
		owner:   owner,
		expires: time.Now().Add(uploadLifetime),
		expiry:  time.AfterFunc(uploadLifetime, func() { u.remove(id) }),
	}
	return id, nil
}

func (u *uploads) remove(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.drop(id)
}

// drop deletes an upload. u.mu must be held. The space of a file that is still
// being received stays reserved until finish, because its memory is in use.
func (u *uploads) drop(id string) {
	f := u.files[id]
	if f == nil {
		return
	}
	f.expiry.Stop()
	if f.state != uploadReceiving {
		u.held -= f.reserved
	}
	delete(u.files, id)
}

// dropSent deletes files that were already sent until there is enough room.
// They are only kept in case they go to another room.
func (u *uploads) dropSent(enough func() bool) {
	for id, f := range u.files {
		if enough() {
			return
		}
		if f.sent {
			u.drop(id)
		}
	}
}

// clear drops everything when the Matrix client stops.
func (u *uploads) clear(owner *uploadOwner) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if owner != nil {
		owner.closed = true
	}
	for id, f := range u.files {
		if f.owner == owner {
			u.drop(id)
		}
	}
}

// begin reserves space for a file of the given size. Every successful call needs a call of finish.
func (u *uploads) begin(id string, size int64) (f *upload, status int, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	f = u.files[id]
	switch {
	case f == nil:
		return nil, http.StatusNotFound, errors.New("this upload link doesn't exist or has expired")
	case f.state != uploadWaiting:
		return nil, http.StatusConflict, errors.New("this upload link has already been used")
	}
	u.dropSent(func() bool { return u.held+size <= maxUploadsHeld })
	if u.held+size > maxUploadsHeld {
		return nil, http.StatusServiceUnavailable, errors.New("too many files are waiting to be sent; send them or try again in a few minutes")
	}
	f.state, f.reserved = uploadReceiving, size
	u.held += size
	return f, 0, nil
}

// finish stores the received file. After an error the link can be used again.
// It returns false if the link has expired in the meantime.
func (u *uploads) finish(id string, f *upload, data []byte, filename, mime string, err error) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	expired := u.files[id] != f
	if expired || err != nil {
		u.held -= f.reserved
		f.state, f.reserved = uploadWaiting, 0
		return !expired
	}
	f.state, f.data, f.filename, f.mime = uploadStored, data, filename, mime
	return true
}

// get returns a stored file. The caller must not change data.
func (u *uploads) get(owner *uploadOwner, id string) (data []byte, filename, mime string, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	f := u.files[id]
	switch {
	case f == nil || f.owner != owner:
		return nil, "", "", errors.New("unknown or expired upload_id; the file has to be uploaded again")
	case f.state != uploadStored:
		return nil, "", "", errors.New("no file has been uploaded for this upload_id yet; PUT it to the upload link first")
	}
	return f.data, f.filename, f.mime, nil
}

func (u *uploads) markSent(owner *uploadOwner, id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if f := u.files[id]; f != nil && f.owner == owner {
		f.sent = true
	}
}

// uploadedName makes a plain file name out of the path that the client asked for.
func uploadedName(raw string) string {
	raw = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(strings.ReplaceAll(raw, `\`, "/"), ""))
	switch name := path.Base(raw); name {
	case ".", "..", "/":
		return ""
	default:
		return name
	}
}

// Register adds the upload endpoint. It has no other authentication than the
// random ID, so clients that don't know the MCP token can use it too.
func (u *uploads) Register(mux *http.ServeMux) {
	mux.HandleFunc("PUT /upload/{id}", u.handle)
	mux.HandleFunc("PUT /upload/{id}/{filename...}", u.handle)
}

func (u *uploads) handle(w http.ResponseWriter, r *http.Request) {
	size := r.ContentLength
	switch {
	case size < 0:
		http.Error(w, "Content-Length is required", http.StatusLengthRequired)
		return
	case size == 0:
		http.Error(w, "the file is empty", http.StatusBadRequest)
		return
	case size > maxUploadBytes:
		http.Error(w, fmt.Sprintf("file larger than %d bytes", maxUploadBytes), http.StatusRequestEntityTooLarge)
		return
	}
	id := r.PathValue("id")
	f, status, err := u.begin(id, size)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	// A stalled upload must not keep its space for longer than the link lives.
	_ = http.NewResponseController(w).SetReadDeadline(f.expires)
	data := make([]byte, size)
	_, err = io.ReadFull(r.Body, data)
	filename := uploadedName(r.PathValue("filename"))
	mime, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	stored := u.finish(id, f, data, filename, strings.TrimSpace(mime), err)
	switch {
	case !stored:
		http.Error(w, "this upload link has expired", http.StatusNotFound)
	case err != nil:
		http.Error(w, "the upload was interrupted; try again", http.StatusBadRequest)
	default:
		writeJSON(w, http.StatusCreated, map[string]any{"upload_id": id, "filename": filename, "size": size})
	}
}
