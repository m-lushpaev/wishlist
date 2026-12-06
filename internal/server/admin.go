package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/m-lushpaev/wishlist/internal/catalog"
	"github.com/m-lushpaev/wishlist/internal/profile"
	"github.com/m-lushpaev/wishlist/internal/store"
)

type adminReservation struct {
	WishName, WishID string
	CreatedAt        time.Time
}
type adminProfileView struct {
	Form         adminFormView
	Entries      []entry
	Reservations []adminReservation
}

type adminFormView struct {
	Profile                       profile.Profile
	Wish                          catalog.Wish
	Revision                      int64
	Snapshot, CSRF, Action, Error string
	Draft                         string
	HasGit, Hidden                bool
}

var draftID = regexp.MustCompile(`^gift-[a-f0-9]{32}$`)

func newAdminForm(prof profile.Profile, csrf string) adminFormView {
	var random [16]byte
	rand.Read(random[:])
	return adminFormView{
		Profile: prof,
		CSRF:    csrf,
		Action:  "/admin/" + prof.Slug + "/wishes",
		Draft:   "gift-" + hex.EncodeToString(random[:]),
	}
}

func editAdminForm(prof profile.Profile, csrf, snapshot string, e entry) adminFormView {
	return adminFormView{
		Profile:  prof,
		Wish:     e.Wish,
		Revision: e.Revision,
		Snapshot: snapshot,
		CSRF:     csrf,
		Action:   "/admin/" + prof.Slug + "/wishes/" + e.Wish.ID,
		HasGit:   e.HasGit,
		Hidden:   e.Hidden,
	}
}

func (s *Server) canEdit(r *http.Request, p string) bool {
	return s.enabled(p) && (hasGroup(r.Header.Get("Remote-Groups"), "admins") || hasGroup(r.Header.Get("Remote-Groups"), "wishlist-"+p))
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request, p string) bool {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireHost(w, r, s.config.AdminHost) {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return false
	}
	user := strings.TrimSpace(r.Header.Get("Remote-User"))
	if user == "" || len(user) > 120 {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return false
	}
	if p != "" {
		if !s.enabled(p) {
			http.NotFound(w, r)
			return false
		}
		if !s.canEdit(r, p) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return false
		}
		return true
	}
	for _, p := range profile.All() {
		if s.canEdit(r, p.Slug) {
			return true
		}
	}
	http.Error(w, "Forbidden", http.StatusForbidden)
	return false
}

func (s *Server) admin(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(w, r, "") {
		return
	}
	var profiles []profile.Profile
	for _, p := range profile.All() {
		if s.canEdit(r, p.Slug) {
			profiles = append(profiles, p)
		}
	}
	s.execute(w, r, "admin.html", profiles)
}

func (s *Server) adminProfile(w http.ResponseWriter, r *http.Request) {
	p := r.PathValue("profile")
	if !s.authorize(w, r, p) {
		return
	}
	data, err := s.effective(r.Context(), p)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	reservations, err := s.database.List(r.Context(), p)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	prof, _ := profile.Lookup(p)
	view := adminProfileView{Form: newAdminForm(prof, ensureCSRF(w, r)), Entries: data.Entries}
	names := map[string]string{}
	for _, e := range data.Entries {
		names[e.Wish.ID] = e.Wish.Name
	}
	for _, reservation := range reservations {
		name := names[reservation.WishID]
		if name == "" {
			name = reservation.WishName
		}
		if name == "" {
			name = reservation.WishID
		}
		view.Reservations = append(view.Reservations, adminReservation{WishName: name, WishID: reservation.WishID, CreatedAt: reservation.CreatedAt})
	}
	sort.Slice(view.Reservations, func(i, j int) bool {
		a, b := view.Reservations[i], view.Reservations[j]
		if a.CreatedAt.Equal(b.CreatedAt) {
			return a.WishID < b.WishID
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
	s.execute(w, r, "admin-profile.html", view)
}

func findEntry(entries []entry, id string) (entry, bool) {
	for _, e := range entries {
		if e.Wish.ID == id {
			return e, true
		}
	}
	return entry{}, false
}

func (s *Server) adminEdit(w http.ResponseWriter, r *http.Request) {
	p := r.PathValue("profile")
	if !s.authorize(w, r, p) {
		return
	}
	data, err := s.effective(r.Context(), p)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	e, ok := findEntry(data.Entries, r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	prof, _ := profile.Lookup(p)
	view := editAdminForm(prof, ensureCSRF(w, r), data.Snapshot.Revision, e)
	s.execute(w, r, "admin-form.html", view)
}

func (s *Server) parseAdminPost(w http.ResponseWriter, r *http.Request) bool {
	if !s.authorize(w, r, r.PathValue("profile")) || !s.validPost(w, r, s.config.AdminHost, 6*1024*1024) {
		return false
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var err error
	if mediaType == "multipart/form-data" {
		err = r.ParseMultipartForm(6 * 1024 * 1024)
	} else if mediaType == "application/x-www-form-urlencoded" {
		err = r.ParseForm()
	} else {
		http.Error(w, "Некорректный тип формы", http.StatusBadRequest)
		return false
	}
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			http.Error(w, "Файл слишком большой", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Некорректная форма", http.StatusBadRequest)
		}
		return false
	}
	if len(r.PostForm) > 16 {
		http.Error(w, "Слишком много полей", http.StatusBadRequest)
		return false
	}
	for _, v := range r.PostForm {
		if len(v) != 1 {
			http.Error(w, "Повтор поля формы", http.StatusBadRequest)
			return false
		}
	}
	if !validCSRF(r) {
		http.Error(w, "Форма устарела. Обновите страницу.", http.StatusForbidden)
		return false
	}
	if p := r.PostForm.Get("profile"); p != "" && p != r.PathValue("profile") {
		http.Error(w, "Чужой профиль", http.StatusForbidden)
		return false
	}
	return true
}

func removeMultipart(r *http.Request) {
	if r.MultipartForm != nil {
		r.MultipartForm.RemoveAll()
	}
}

func formText(r *http.Request, field string) string {
	return strings.TrimSpace(strings.ReplaceAll(r.PostForm.Get(field), "\r\n", "\n"))
}

func (s *Server) adminSave(w http.ResponseWriter, r *http.Request) {
	defer removeMultipart(r)
	if !s.parseAdminPost(w, r) {
		return
	}
	p := r.PathValue("profile")
	data, err := s.effective(r.Context(), p)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	prof, _ := profile.Lookup(p)
	csrf := r.PostForm.Get("csrf")
	id := r.PathValue("id")
	view := adminFormView{Profile: prof, CSRF: csrf, Action: "/admin/" + p + "/wishes"}
	var existing entry
	var stale bool
	if id == "" {
		// Keep one ID per form so a replay cannot create a second gift.
		id = r.PostForm.Get("draft")
		if !draftID.MatchString(id) {
			http.Error(w, "Форма устарела. Обновите страницу.", http.StatusBadRequest)
			return
		}
		view.Draft = id
		_, stale = findEntry(data.Entries, id)
	} else {
		var found bool
		existing, found = findEntry(data.Entries, id)
		if !found {
			http.NotFound(w, r)
			return
		}
		view = editAdminForm(prof, csrf, r.PostForm.Get("snapshot"), existing)
		revision, err := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
		if err != nil || revision < 0 {
			http.Error(w, "Форма устарела. Обновите страницу.", http.StatusBadRequest)
			return
		}
		view.Revision = revision
		stale = revision != existing.Revision || view.Snapshot != data.Snapshot.Revision
	}
	wish := catalog.Wish{
		Profile:     p,
		ID:          id,
		Name:        strings.TrimSpace(r.PostForm.Get("name")),
		URL:         strings.TrimSpace(r.PostForm.Get("url")),
		Description: formText(r, "description"),
		Note:        formText(r, "note"),
		Category:    strings.TrimSpace(r.PostForm.Get("category")),
		Image:       existing.Wish.Image,
	}
	if wish.Image == "" {
		wish.Image = catalog.Placeholder
	}
	view.Wish = wish
	fail := func(status int, message string) {
		view.Error = message
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		s.execute(w, r, "admin-form.html", view)
	}
	conflict := "Подарок уже сохранён или изменён. Откройте список, чтобы сверить изменения."
	if stale {
		fail(http.StatusConflict, conflict)
		return
	}
	media, err := readUpload(r, p)
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	if media == nil {
		media, err = captureAsset(data.Snapshot.Root, wish)
		if err != nil {
			fail(http.StatusBadRequest, "Не удалось сохранить фото. Загрузите JPEG, PNG или WebP.")
			return
		}
	}
	if media != nil {
		wish.Image = media.Path()
	}
	if err = catalog.Validate(data.Snapshot.Root, wish, true); err != nil {
		fail(http.StatusBadRequest, "Введите название. Если добавляете ссылку, используйте полный адрес с https:// или http://.")
		return
	}
	if err = s.database.SaveOverride(r.Context(), store.Override{Wish: wish, Hidden: existing.Hidden}, view.Revision, media); err != nil {
		if errors.Is(err, store.ErrConflict) {
			fail(http.StatusConflict, conflict)
			return
		}
		s.internalError(w, r, err)
		return
	}
	s.audit(r, "save", id)
	http.Redirect(w, r, "/admin/"+p, http.StatusSeeOther)
}

func (s *Server) adminAction(w http.ResponseWriter, r *http.Request, reset bool) {
	defer removeMultipart(r)
	if !s.parseAdminPost(w, r) {
		return
	}
	p, id := r.PathValue("profile"), r.PathValue("id")
	data, err := s.effective(r.Context(), p)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	e, found := findEntry(data.Entries, id)
	if !found {
		http.NotFound(w, r)
		return
	}
	revision, err := strconv.ParseInt(r.PostForm.Get("revision"), 10, 64)
	if err != nil || revision != e.Revision || r.PostForm.Get("snapshot") != data.Snapshot.Revision {
		http.Error(w, "Список изменился. Обновите страницу.", http.StatusConflict)
		return
	}
	action := "hide"
	if reset {
		if !e.HasGit || e.Revision == 0 {
			http.Error(w, "Нет версии Git для возврата", http.StatusBadRequest)
			return
		}
		err = s.database.ResetOverride(r.Context(), p, id, revision)
		action = "reset"
	} else {
		hidden := r.PostForm.Get("hidden")
		if hidden != "true" && hidden != "false" {
			http.Error(w, "Некорректное состояние", http.StatusBadRequest)
			return
		}
		media, captureErr := captureAsset(data.Snapshot.Root, e.Wish)
		if captureErr != nil {
			http.Error(w, "Не удалось сохранить изображение. Загрузите новое перед скрытием.", http.StatusBadRequest)
			return
		}
		if media != nil {
			e.Wish.Image = media.Path()
		}
		err = s.database.SaveOverride(r.Context(), store.Override{Wish: e.Wish, Hidden: hidden == "true"}, revision, media)
	}
	if errors.Is(err, store.ErrConflict) {
		http.Error(w, "Позиция уже изменена. Обновите страницу.", http.StatusConflict)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.audit(r, action, id)
	http.Redirect(w, r, "/admin/"+p, http.StatusSeeOther)
}

func (s *Server) adminHide(w http.ResponseWriter, r *http.Request)  { s.adminAction(w, r, false) }
func (s *Server) adminReset(w http.ResponseWriter, r *http.Request) { s.adminAction(w, r, true) }
func (s *Server) audit(r *http.Request, action, id string) {
	slog.Info("catalog changed", "user", r.Header.Get("Remote-User"), "action", action, "profile", r.PathValue("profile"), "wish_id", id)
}
