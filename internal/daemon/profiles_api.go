package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/devXpro/backpocket/internal/profiles"
	"github.com/devXpro/backpocket/internal/qr"
	"github.com/devXpro/backpocket/internal/wgconf"
)

// Profile is a stored profile as the API shows it. It never carries a key:
// Summary is wgconf's redacted view.
type Profile struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Active    bool            `json:"active"`
	CreatedAt string          `json:"created_at"`
	Summary   *wgconf.Summary `json:"summary"`
}

// Request limits of the profile endpoints.
const (
	maxJSONBody   = 64 << 10         // {"name", "config"}: 16 KiB of config, escaped
	maxImage      = 10 << 20         // the QR photo
	maxUploadBody = maxImage + 1<<20 // the photo, the other fields and the multipart framing
	maxNameBody   = 4 << 10          // a name field or a PATCH body
)

var (
	errBadRequest    = errors.New("bad request")
	errBodyTooLarge  = errors.New("request body is too large")
	errImageTooLarge = fmt.Errorf("image is larger than %d MiB", maxImage>>20)
	errNotWireGuard  = errors.New("the QR code does not hold a WireGuard config")
)

func (d *Daemon) listProfiles(w http.ResponseWriter, r *http.Request) {
	if !d.authed(w, r) {
		return
	}
	d.mu.Lock()
	list := make([]Profile, 0, profiles.MaxProfiles)
	for _, m := range d.Profiles.List() {
		list = append(list, d.profileView(m))
	}
	d.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string][]Profile{"profiles": list})
}

// createProfile adds a profile from JSON {"name", "config"} or from a
// multipart form: "name" plus one of "config" (text), "file" (a .conf file)
// or "qr" (a JPEG or PNG photo of the QR code). With ?dry_run=1 it only
// validates and returns the preview; the name may then be empty.
func (d *Daemon) createProfile(w http.ResponseWriter, r *http.Request) {
	if !d.csrfOK(w, r) || !d.authed(w, r) {
		return
	}
	dryRun := r.URL.Query().Get("dry_run") == "1"
	up, err := readUpload(w, r)
	if err != nil {
		profileError(w, err)
		return
	}
	d.mu.Lock()
	err = d.Profiles.CheckName(up.name, dryRun) // the cheap checks before an image is decoded
	d.mu.Unlock()
	if err != nil {
		profileError(w, err)
		return
	}
	config := up.data
	if up.kind == "qr" {
		if config, err = d.decodeQR(up.data); err != nil {
			profileError(w, err)
			return
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if dryRun {
		name, p, err := d.Profiles.Check(up.name, config, true)
		if err != nil {
			profileError(w, err)
			return
		}
		s := p.Summary()
		// 201 like a save (the contract gives one status for this call), but nothing is stored and the id is empty.
		writeJSON(w, http.StatusCreated, Profile{Name: name, CreatedAt: d.Now().UTC().Format(time.RFC3339), Summary: &s})
		return
	}
	m, err := d.Profiles.Add(up.name, config)
	if err != nil {
		profileError(w, err)
		return
	}
	d.Log.Printf("profile %s (%s) added from %s", m.ID, m.Name, up.kind)
	writeJSON(w, http.StatusCreated, d.profileView(m))
}

func (d *Daemon) renameProfile(w http.ResponseWriter, r *http.Request) {
	if !d.csrfOK(w, r) || !d.authed(w, r) {
		return
	}
	var req struct {
		Name *string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxNameBody)).Decode(&req); err != nil {
		profileError(w, bodyError(err))
		return
	}
	if req.Name == nil {
		profileError(w, profiles.ErrNameRequired)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	m, err := d.Profiles.Rename(r.PathValue("id"), *req.Name)
	if err != nil {
		profileError(w, err)
		return
	}
	d.Log.Printf("profile %s renamed to %s", m.ID, m.Name)
	writeJSON(w, http.StatusOK, d.profileView(m))
}

// deleteProfile removes a profile. The active one goes only while the tunnel
// is off; the state then points to no profile.
func (d *Daemon) deleteProfile(w http.ResponseWriter, r *http.Request) {
	if !d.csrfOK(w, r) || !d.authed(w, r) {
		return
	}
	id := r.PathValue("id")
	d.mu.Lock()
	defer d.mu.Unlock()
	m, ok := d.Profiles.Get(id)
	switch {
	case !ok:
		profileError(w, profiles.ErrNotFound)
		return
	case id == d.profile && d.enabled:
		writeError(w, http.StatusConflict, "active_profile", "the active profile cannot be deleted while the tunnel is on")
		return
	case id == d.profile:
		if err := d.save(d.enabled, ""); err != nil {
			profileError(w, fmt.Errorf("save state: %w", err))
			return
		}
		d.profile = ""
	}
	if err := d.Profiles.Delete(id); err != nil {
		profileError(w, err)
		return
	}
	d.Log.Printf("profile %s (%s) deleted", m.ID, m.Name)
	w.WriteHeader(http.StatusNoContent)
}

func (d *Daemon) profileView(m profiles.Meta) Profile {
	v := Profile{ID: m.ID, Name: m.Name, Active: m.ID == d.profile, CreatedAt: m.CreatedAt.UTC().Format(time.RFC3339)}
	if p, err := d.Profiles.Profile(m.ID); err == nil {
		s := p.Summary()
		v.Summary = &s
	} else {
		d.Log.Printf("profile %s unreadable: %v", m.ID, err)
	}
	return v
}

// decodeQR reads a WireGuard config from a photo of its QR code. Decodes run
// one at a time and hand their memory back to the system at once: the router
// has no swap, and a 12 MP photo needs tens of megabytes while it decodes.
func (d *Daemon) decodeQR(img []byte) ([]byte, error) {
	d.qrMu.Lock()
	defer d.qrMu.Unlock()
	defer debug.FreeOSMemory()
	text, err := qr.Decode(img)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(strings.ToLower(text), "[interface]") {
		return nil, errNotWireGuard
	}
	return []byte(text), nil
}

// upload is a create request after reading: the name and one source.
type upload struct {
	name string
	kind string // "config", "file" or "qr"
	data []byte
}

func readUpload(w http.ResponseWriter, r *http.Request) (upload, error) {
	ct := r.Header.Get("Content-Type")
	mt, params, err := mime.ParseMediaType(ct)
	switch {
	case ct == "" || err == nil && mt == "application/json":
		var req struct {
			Name   string `json:"name"`
			Config string `json:"config"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody)).Decode(&req); err != nil {
			return upload{}, bodyError(err)
		}
		return upload{name: req.Name, kind: "config", data: []byte(req.Config)}, nil
	case err == nil && mt == "multipart/form-data" && params["boundary"] != "":
		return readMultipart(w, r)
	}
	return upload{}, fmt.Errorf("%w: Content-Type must be application/json or multipart/form-data", errBadRequest)
}

// readMultipart streams the form, holding each part to its own limit. After
// a part breaks a rule it keeps reading to the end, so the client receives
// the answer instead of a reset connection; the whole body is capped anyway.
func readMultipart(w http.ResponseWriter, r *http.Request) (upload, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBody)
	mr, err := r.MultipartReader()
	if err != nil {
		return upload{}, fmt.Errorf("%w: %w", errBadRequest, err)
	}
	var (
		up   upload
		fail error // the first broken rule
	)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return upload{}, bodyError(err)
		}
		field, limit := part.FormName(), int64(0)
		switch field {
		case "name":
			limit = maxNameBody
		case "config", "file":
			limit = profiles.MaxConfigSize
		case "qr":
			limit = maxImage
		}
		data, err := io.ReadAll(io.LimitReader(part, limit+1))
		if err == nil {
			_, err = io.Copy(io.Discard, part) // the rest of an oversized or unknown part
		}
		if err != nil {
			return upload{}, bodyError(err)
		}
		switch {
		case limit == 0: // unknown fields are ignored
		case field == "name":
			up.name = string(data)
			if len(data) > maxNameBody && fail == nil {
				fail = profiles.ErrNameTooLong
			}
		case len(data) == 0: // an empty file input
		case up.kind != "":
			if fail == nil {
				fail = fmt.Errorf("%w: send only one of config, file or qr", errBadRequest)
			}
		case int64(len(data)) > limit:
			if fail == nil {
				fail = profiles.ErrTooLarge
				if field == "qr" {
					fail = errImageTooLarge
				}
			}
		default:
			up.kind, up.data = field, data
		}
	}
	if fail != nil {
		return upload{}, fail
	}
	if up.kind == "" {
		up.kind = "config" // nothing to parse: answers missing_field
	}
	return up, nil
}

func bodyError(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return errBodyTooLarge
	}
	return fmt.Errorf("%w: %w", errBadRequest, err)
}

// profileError answers with the stable code of err. The messages are fixed
// texts or value-free parser errors: never a key.
func profileError(w http.ResponseWriter, err error) {
	status, code := http.StatusInternalServerError, "internal"
	switch {
	case errors.Is(err, profiles.ErrNotFound):
		status, code = http.StatusNotFound, "not_found"
	case errors.Is(err, profiles.ErrLimitReached):
		status, code = http.StatusConflict, "limit_reached"
	case errors.Is(err, profiles.ErrNameRequired):
		status, code = http.StatusBadRequest, "name_required"
	case errors.Is(err, profiles.ErrNameTooLong):
		status, code = http.StatusBadRequest, "name_too_long"
	case errors.Is(err, profiles.ErrNameTaken):
		status, code = http.StatusConflict, "name_taken"
	case errors.Is(err, profiles.ErrTooLarge), errors.Is(err, errImageTooLarge),
		errors.Is(err, errBodyTooLarge), errors.Is(err, qr.ErrTooLarge):
		status, code = http.StatusRequestEntityTooLarge, "too_large"
	case errors.Is(err, wgconf.ErrTooManyPeers):
		status, code = http.StatusBadRequest, "too_many_peers"
	case errors.Is(err, wgconf.ErrMissingField):
		status, code = http.StatusBadRequest, "missing_field"
	case errors.Is(err, profiles.ErrInvalidConfig):
		status, code = http.StatusBadRequest, "invalid_config"
	case errors.Is(err, qr.ErrUnsupported):
		status, code = http.StatusUnsupportedMediaType, "unsupported_image"
	case errors.Is(err, qr.ErrNotFound):
		status, code = http.StatusBadRequest, "qr_not_found"
	case errors.Is(err, errNotWireGuard):
		status, code = http.StatusBadRequest, "qr_not_wireguard"
	case errors.Is(err, errBadRequest):
		status, code = http.StatusBadRequest, "bad_request"
	}
	writeError(w, status, code, err.Error())
}
