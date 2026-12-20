// Package web sirve las páginas HTML de la instancia (ADR-008): el perfil público y el login del panel (ADR-009).
package web

//go:generate go tool templ generate
//go:generate ../../scripts/tailwind.sh styles/input.css static/app.css

import (
	"embed"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/duv0-x/gremio/internal/auth"
	"github.com/duv0-x/gremio/internal/dojo"
	"github.com/duv0-x/gremio/internal/instance"
	"github.com/duv0-x/gremio/internal/medals"
	"github.com/duv0-x/gremio/internal/plugins"
	"github.com/duv0-x/gremio/internal/profile"
	"github.com/duv0-x/gremio/internal/store"
)

//go:embed static
var staticFS embed.FS

// Server sirve la web pública de la instancia.
type Server struct {
	st       *store.Store
	version  string
	auth     *auth.Auth
	mail     Mailer   // nil si el SMTP no está configurado: el login avisa que no puede enviar
	profiles Profiles // guarda los cambios del panel
	plugins  *plugins.Manager
	// Dojo es el libro único de la instancia (ADR-013). Lo crea serve, que es donde se registran los suscriptores
	// (medallas, actividad): un segundo NewLedger no les avisaría de lo que se agrega desde la web.
	Dojo *dojo.Ledger
	// medals es el Engine de serve, el mismo que se suscribe al libro: la ficha lee las medallas ganadas y el panel
	// revisa las externas al habilitar GitHub sin otorgar dos veces (gremio#142).
	medals *medals.Engine
	// bg lleva el trabajo que el panel deja en segundo plano (la revisión de medallas externas); los tests lo esperan.
	bg sync.WaitGroup
}

func New(st *store.Store, version string, mail Mailer, profiles Profiles, ledger *dojo.Ledger, awards *medals.Engine) *Server {
	if version == "" {
		version = "dev"
	}
	return &Server{st: st, version: version, auth: auth.New(st), mail: mail, profiles: profiles, plugins: plugins.NewManager(st),
		Dojo: ledger, medals: awards}
}

// Register agrega las rutas web al mux.
func (s *Server) Register(mux *http.ServeMux) {
	static, _ := fs.Sub(staticFS, "static")
	files := http.FileServerFS(static)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Las URLs llevan ?v=<versión>: cambian con cada release, así que se pueden cachear sin límite.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		files.ServeHTTP(w, r)
	})))
	mux.HandleFunc("GET /{handle}", s.getProfile)
	// {view...} y no {view}: así /static/ es más específico y no choca.
	mux.HandleFunc("GET /{handle}/{view...}", s.getProfile)
	mux.HandleFunc("GET /{$}", s.getRoot)
	s.registerPanel(mux)
}

// getRoot lleva al perfil: la instancia es de un solo usuario (ADR-001).
func (s *Server) getRoot(w http.ResponseWriter, r *http.Request) {
	inst, err := instance.Load(r.Context(), s.st.Read)
	if err != nil {
		slog.Error("instancia", "err", err)
		http.Error(w, "instancia no disponible", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/@"+inst.Username, http.StatusFound)
}

func (s *Server) getProfile(w http.ResponseWriter, r *http.Request) {
	handle, ok := strings.CutPrefix(r.PathValue("handle"), "@")
	if !ok {
		http.NotFound(w, r)
		return
	}
	inst, err := instance.Load(r.Context(), s.st.Read)
	if err != nil || handle != inst.Username {
		http.NotFound(w, r)
		return
	}
	doc, err := s.st.Read.GetProfile(r.Context())
	if err != nil {
		slog.Error("perfil", "err", err)
		http.Error(w, "perfil no disponible", http.StatusInternalServerError)
		return
	}
	res, err := profile.Load(doc)
	if err != nil {
		slog.Error("perfil", "err", err)
		http.Error(w, "perfil no disponible", http.StatusInternalServerError)
		return
	}
	page := Page{
		Resume:   res,
		Username: inst.Username,
		Handle:   "@" + inst.Username + "@" + inst.AccountDomain.String,
		Actor:    inst.Host.String + "/users/" + inst.Username,
		Version:  s.version,
		Now:      time.Now().UTC(),
	}
	if page.Book, err = s.Dojo.List(r.Context()); err != nil {
		slog.Error("libro del dojo", "err", err)
		http.Error(w, "perfil no disponible", http.StatusInternalServerError)
		return
	}
	page.Executions = dojoExecutions(page.Book)
	page.Tab = "ficha"
	page.HasCV = s.hasCV()
	if page.HasActivity, err = s.st.Read.HasEventNotes(r.Context()); err != nil {
		slog.Error("actividad", "err", err)
	}
	if page.Medals, err = s.medals.Medals(r.Context()); err != nil {
		slog.Error("medallas", "err", err) // la ficha se muestra igual, sin la fila
	}
	switch slug := r.PathValue("view"); slug {
	case "":
	case "dojo.json":
		s.serveDojoBook(w, r, page.Handle)
		return
	case "cv.pdf":
		s.serveCV(w, r, res.Basics.Name)
		return
	case "contacto":
		// La pestaña Contacto se quitó: el contacto rápido son los botones fijos.
		http.Redirect(w, r, "/@"+inst.Username+"/cv", http.StatusMovedPermanently)
		return
	case "seguir":
		target, ok := page.followURL(r.URL.Query().Get("instancia"))
		if !ok {
			http.Error(w, "Escribe el nombre de tu instancia, por ejemplo mastodon.social.", http.StatusBadRequest)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Robots-Tag", "noindex")
		http.Redirect(w, r, target, http.StatusFound)
		return
	case "cv":
		page.Tab = slug
	case "proyectos":
		// La pestaña Proyectos pasó a llamarse Portafolio (gremio#111).
		http.Redirect(w, r, "/@"+inst.Username+"/portafolio", http.StatusMovedPermanently)
		return
	case "actividad":
		if !page.HasActivity {
			http.NotFound(w, r)
			return
		}
		rows, err := s.st.Read.ListEventNotes(r.Context(), maxActivity)
		if err != nil {
			slog.Error("actividad", "err", err)
			http.Error(w, "no se pudo leer la actividad", http.StatusInternalServerError)
			return
		}
		for _, n := range rows {
			a, err := activityFrom(n)
			if err != nil {
				slog.Warn("evento de actividad ilegible", "note", n.ID, "err", err)
				continue
			}
			page.Activity = append(page.Activity, a)
		}
		page.Tab = slug
	case "portafolio":
		if !page.hasPortfolio() {
			http.NotFound(w, r)
			return
		}
		page.Tab = slug
	default:
		i := slices.IndexFunc(res.Gremio.Views, func(v profile.View) bool { return v.Slug == slug })
		// La primera vista vive en /@usuario: su slug no es una segunda URL.
		if i <= 0 {
			http.NotFound(w, r)
			return
		}
		page.View = i
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Sin scripts de terceros ni inline: solo static/cinta.js, vista.js y tip.js, todos opcionales.
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	// El handle @usuario@dominio parece un email: no-transform evita que un proxy como Cloudflare lo ofusque.
	w.Header().Set("Cache-Control", "no-transform")
	if err := ProfilePage(page).Render(r.Context(), w); err != nil {
		slog.Error("render perfil", "err", err)
	}
}
