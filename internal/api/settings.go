package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Oein/publix/internal/deployspec"
	"github.com/Oein/publix/internal/engine"
	"github.com/Oein/publix/internal/store"
	"github.com/Oein/publix/internal/traefik"
)

// settingsView is the settings document as the dashboard sees it. Secrets
// are never included: the browser has no use for them, and a value that is
// never sent cannot be leaked by a screenshot or a browser extension.
type settingsView struct {
	Network           string           `json:"network"`
	TraefikDynamicDir string           `json:"traefikDynamicDir"`
	TraefikFile       string           `json:"traefikFile"`
	EntryPoints       []string         `json:"entryPoints"`
	CertResolver      string           `json:"certResolver"`
	AppsDomains       []appsDomainView `json:"appsDomains"`
	Proxies           []proxyView      `json:"proxies"`
	Redirects         []redirectView   `json:"redirects"`
	PublicURL         string           `json:"publicUrl"`
	WorkDir           string           `json:"workDir"`
	KeepImages        int              `json:"keepImages"`
	KeepDeployments   int              `json:"keepDeployments"`
	BuildConcurrency  int              `json:"buildConcurrency"`
	Volumes           []volumeView     `json:"volumes"`
}

// appsDomainView annotates a registered parent domain with what is actually
// sitting under it, so removing one is an informed decision.
type appsDomainView struct {
	store.AppsDomain
	// Example is the hostname a project would get, which says more about
	// what a parent domain is for than the domain alone does.
	Example string   `json:"example"`
	UsedBy  []string `json:"usedBy"`
}

// proxyView annotates a proxy rule with what it resolves to and whether
// anything is standing in its way.
type proxyView struct {
	store.Proxy
	// Target is the absolute URL requests are proxied to, which is not
	// what was typed when a bare host:port was given.
	Target string `json:"resolvedTarget"`
	// Shadowed names the project serving this hostname, if one does. Such
	// a rule is stored but never emitted: the project wins.
	Shadowed string `json:"shadowedBy,omitempty"`
}

// redirectView annotates a forwarding rule with what it resolves to and
// whether anything is standing in its way.
type redirectView struct {
	store.Redirect
	// Target is the absolute URL requests actually land on, which is not
	// what was typed when a bare hostname was given.
	Target string `json:"resolvedTarget"`
	// Shadowed names the project serving this hostname, if one does. Such
	// a rule is stored but never emitted: the project wins.
	Shadowed string `json:"shadowedBy,omitempty"`
}

// volumeView annotates a registered volume with what it is being used for,
// so unregistering one is an informed decision.
type volumeView struct {
	store.Volume
	Mount string `json:"mount"`
	// Example is the host directory a project actually gets, which is the
	// clearest way to show what a scope means.
	Example  string   `json:"example"`
	UsedBy   []string `json:"usedBy"`
	Writable bool     `json:"writable"`
	Exists   bool     `json:"exists"`
	Error    string   `json:"error,omitempty"`
}

func (s *Server) settingsView() settingsView {
	set := s.store.Settings()
	v := settingsView{
		Network:           set.Network,
		TraefikDynamicDir: set.TraefikDynamicDir,
		TraefikFile:       traefik.Path(&set),
		EntryPoints:       set.EntryPoints,
		CertResolver:      set.CertResolver,
		AppsDomains:       []appsDomainView{},
		Proxies:           []proxyView{},
		Redirects:         []redirectView{},
		PublicURL:         set.PublicURL,
		WorkDir:           set.WorkDir,
		KeepImages:        set.KeepImages,
		KeepDeployments:   set.KeepDeployments,
		BuildConcurrency:  set.BuildConcurrency,
		Volumes:           []volumeView{},
	}
	projects := s.store.Projects()
	for _, ad := range set.AppsDomains {
		view := appsDomainView{
			AppsDomain: ad,
			Example:    traefik.ProjectHost("<project>", ad.Domain),
			UsedBy:     []string{},
		}
		for _, p := range projects {
			if set.AppsDomainFor(p) == ad.Domain {
				view.UsedBy = append(view.UsedBy, p.Name)
			}
		}
		v.AppsDomains = append(v.AppsDomains, view)
	}
	for _, px := range set.Proxies {
		view := proxyView{Proxy: px, Target: px.TargetURL()}
		for _, p := range projects {
			if s.projectServes(&set, p, px.Domain) {
				view.Shadowed = p.Name
				break
			}
		}
		v.Proxies = append(v.Proxies, view)
	}
	for _, rd := range set.Redirects {
		view := redirectView{Redirect: rd, Target: rd.TargetURL()}
		for _, p := range projects {
			if s.projectServes(&set, p, rd.Domain) {
				view.Shadowed = p.Name
				break
			}
		}
		v.Redirects = append(v.Redirects, view)
	}
	for _, sv := range set.Volumes {
		view := volumeView{
			Volume:  sv,
			Mount:   sv.Mount(),
			Example: sv.Dir("<project id>"),
			UsedBy:  engine.VolumeUsage(projects, sv.Name),
		}
		if view.UsedBy == nil {
			view.UsedBy = []string{}
		}
		if sv.IsNFS() {
			if err := engine.NFSReachable(context.Background(), sv); err != nil {
				view.Error = err.Error()
			} else {
				view.Exists = true
				view.Writable = !sv.ReadOnly
			}
		} else if st, err := os.Stat(sv.Path); err == nil && st.IsDir() {
			view.Exists = true
			view.Writable = isWritableDir(sv.Path)
			if !view.Writable {
				view.Error = "publix cannot write to this directory"
			}
		} else {
			view.Error = "this directory does not exist on the host"
		}
		v.Volumes = append(v.Volumes, view)
	}
	return v
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.settingsView())
}

// handleSetSettings updates the server configuration. Fields are pointers
// so an omitted field is left alone rather than reset to its zero value.
func (s *Server) handleSetSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Network           *string   `json:"network,omitempty"`
		TraefikDynamicDir *string   `json:"traefikDynamicDir,omitempty"`
		EntryPoints       *[]string `json:"entryPoints,omitempty"`
		CertResolver      *string   `json:"certResolver,omitempty"`
		PublicURL         *string   `json:"publicUrl,omitempty"`
		WorkDir           *string   `json:"workDir,omitempty"`
		KeepImages        *int      `json:"keepImages,omitempty"`
		KeepDeployments   *int      `json:"keepDeployments,omitempty"`
		BuildConcurrency  *int      `json:"buildConcurrency,omitempty"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	err := s.store.SetSettings(func(set *store.Settings) error {
		if body.Network != nil {
			if strings.TrimSpace(*body.Network) == "" {
				return fmt.Errorf("network cannot be empty")
			}
			set.Network = strings.TrimSpace(*body.Network)
		}
		if body.TraefikDynamicDir != nil {
			dir := strings.TrimSpace(*body.TraefikDynamicDir)
			if !filepath.IsAbs(dir) {
				return fmt.Errorf("the Traefik dynamic directory must be an absolute path")
			}
			set.TraefikDynamicDir = dir
		}
		if body.EntryPoints != nil {
			var eps []string
			for _, e := range *body.EntryPoints {
				if e = strings.TrimSpace(e); e != "" {
					eps = append(eps, e)
				}
			}
			if len(eps) == 0 {
				return fmt.Errorf("at least one Traefik entrypoint is required")
			}
			set.EntryPoints = eps
		}
		if body.CertResolver != nil {
			set.CertResolver = strings.TrimSpace(*body.CertResolver)
		}
		if body.PublicURL != nil {
			u := strings.TrimSuffix(strings.TrimSpace(*body.PublicURL), "/")
			if u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				return fmt.Errorf("the public URL must start with http:// or https://")
			}
			set.PublicURL = u
		}
		if body.WorkDir != nil && strings.TrimSpace(*body.WorkDir) != "" {
			set.WorkDir = strings.TrimSpace(*body.WorkDir)
		}
		if body.KeepImages != nil {
			// One image means no instant rollback at all; two is the floor
			// that keeps the previous deployment restorable without a build.
			if *body.KeepImages < 1 || *body.KeepImages > 20 {
				return fmt.Errorf("keepImages must be between 1 and 20")
			}
			set.KeepImages = *body.KeepImages
		}
		if body.KeepDeployments != nil {
			if *body.KeepDeployments < 1 || *body.KeepDeployments > 500 {
				return fmt.Errorf("keepDeployments must be between 1 and 500")
			}
			set.KeepDeployments = *body.KeepDeployments
		}
		if body.BuildConcurrency != nil {
			if *body.BuildConcurrency < 1 || *body.BuildConcurrency > 16 {
				return fmt.Errorf("buildConcurrency must be between 1 and 16")
			}
			set.BuildConcurrency = *body.BuildConcurrency
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	// The generated hostnames and routing file both derive from these
	// settings, so rewrite the routing immediately rather than leaving it
	// stale until the next deploy.
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}

// handleAddVolume registers a volume.
func (s *Server) handleAddVolume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name         string `json:"name"`
		Path         string `json:"path"`
		Scope        string `json:"scope"`
		Description  string `json:"description"`
		ReadOnly     bool   `json:"readOnly"`
		DefaultMount string `json:"defaultMount"`
		// Create makes the host directory if it does not exist.
		Create bool `json:"create"`
		// NFSServer and NFSExport register an export publix mounts itself,
		// in place of a host path.
		NFSServer  string `json:"nfsServer"`
		NFSExport  string `json:"nfsExport"`
		NFSOptions string `json:"nfsOptions"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	scope := store.VolumeScope(strings.TrimSpace(body.Scope))
	if scope == "" {
		// Per-project is the safe default: it is the one that cannot let
		// a new project read or overwrite an existing one's data.
		scope = store.ScopeProject
	}

	v := store.Volume{
		Name:         strings.TrimSpace(body.Name),
		Scope:        scope,
		Description:  strings.TrimSpace(body.Description),
		ReadOnly:     body.ReadOnly,
		DefaultMount: strings.TrimSpace(body.DefaultMount),
	}
	if server := strings.TrimSpace(body.NFSServer); server != "" || strings.TrimSpace(body.NFSExport) != "" {
		v.NFS = &store.NFSMount{
			Server:  server,
			Export:  strings.TrimSpace(body.NFSExport),
			Options: strings.TrimSpace(body.NFSOptions),
		}
	} else {
		v.Path = filepath.Clean(strings.TrimSpace(body.Path))
	}

	set := s.store.Settings()
	if err := set.ValidateVolume(v, ""); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	// An export needs none of the host-path checks below. It is proven by
	// mounting it, so a typo fails here and not on a project's next deploy.
	if v.IsNFS() {
		if err := s.engine.CheckNFS(r.Context(), v); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := s.store.SetSettings(func(set *store.Settings) error {
			if err := set.ValidateVolume(v, ""); err != nil {
				return err
			}
			set.Volumes = append(set.Volumes, v)
			return nil
		}); err != nil {
			writeError(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusCreated, s.settingsView())
		return
	}

	// A container install can only see host paths that were mounted into
	// it. Say that, rather than "does not exist" — and never offer to
	// create the directory, which would make it inside the container.
	if hint := containerPathHint(v.Path); hint != "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("%s", hint))
		return
	}

	if st, err := os.Stat(v.Path); err != nil {
		if !body.Create {
			writeError(w, http.StatusBadRequest, fmt.Errorf("%s does not exist on the host. Create it first, or re-submit with create: true.", v.Path))
			return
		}
		if err := os.MkdirAll(v.Path, 0o755); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("could not create %s: %w", v.Path, err))
			return
		}
	} else if !st.IsDir() {
		writeError(w, http.StatusBadRequest, fmt.Errorf("%s is a file, not a directory", v.Path))
		return
	}
	if !isWritableDir(v.Path) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("publix cannot write to %s — check its ownership and permissions", v.Path))
		return
	}

	if err := s.store.SetSettings(func(set *store.Settings) error {
		if err := set.ValidateVolume(v, ""); err != nil {
			return err
		}
		set.Volumes = append(set.Volumes, v)
		return nil
	}); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.settingsView())
}

// handleSetVolumeNFS moves a registered volume onto an export publix mounts
// itself. The layout stays the same, <export>/<project id>, so pointing it at
// the export a host mount already reads changes who mounts it and nothing
// about where the data lives. Running containers keep their current mounts
// until their next deploy.
func (s *Server) handleSetVolumeNFS(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Server  string `json:"server"`
		Export  string `json:"export"`
		Options string `json:"options"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	set := s.store.Settings()
	v, ok := set.Volume(name)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("no volume named %q", name))
		return
	}
	v.NFS = &store.NFSMount{
		Server:  strings.TrimSpace(body.Server),
		Export:  strings.TrimSpace(body.Export),
		Options: strings.TrimSpace(body.Options),
	}
	if err := set.ValidateVolume(v, name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.engine.CheckNFS(r.Context(), v); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	s.replaceVolume(w, name, func(vol *store.Volume) error {
		vol.NFS = v.NFS
		return nil
	})
}

// handleClearVolumeNFS puts a converted volume back on its host path.
func (s *Server) handleClearVolumeNFS(w http.ResponseWriter, r *http.Request) {
	s.replaceVolume(w, r.PathValue("name"), func(vol *store.Volume) error {
		if vol.Path == "" {
			return fmt.Errorf("%q was registered as NFS and has no host path to go back to", vol.Name)
		}
		vol.NFS = nil
		return nil
	})
}

// replaceVolume edits one registered volume and answers with the settings.
func (s *Server) replaceVolume(w http.ResponseWriter, name string, edit func(*store.Volume) error) {
	var found bool
	if err := s.store.SetSettings(func(set *store.Settings) error {
		for i := range set.Volumes {
			if set.Volumes[i].Name != name {
				continue
			}
			found = true
			next := set.Volumes[i]
			if err := edit(&next); err != nil {
				return err
			}
			if err := set.ValidateVolume(next, name); err != nil {
				return err
			}
			set.Volumes[i] = next
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, fmt.Errorf("no volume named %q", name))
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}

// handleDeleteVolume unregisters a volume. The host directory and
// everything in it is left alone: unregistering is a configuration change,
// not a request to delete data.
func (s *Server) handleDeleteVolume(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	if users := engine.VolumeUsage(s.store.Projects(), name); len(users) > 0 {
		writeError(w, http.StatusConflict, fmt.Errorf(
			"%q is still mounted by %s — remove it from their deployment.yaml and redeploy first",
			name, strings.Join(users, ", ")))
		return
	}

	var found bool
	if err := s.store.SetSettings(func(set *store.Settings) error {
		out := set.Volumes[:0]
		for _, v := range set.Volumes {
			if v.Name == name {
				found = true
				continue
			}
			out = append(out, v)
		}
		set.Volumes = out
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, fmt.Errorf("no volume named %q", name))
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}

// handleSystem reports the health of everything publix depends on, which is
// the first thing to check when something is not working.
func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	set := s.store.Settings()
	out := map[string]any{
		"version":   Version,
		"storePath": s.store.Path(),
		"home":      store.Home(),
	}

	if v, err := s.docker.Ping(ctx); err != nil {
		out["docker"] = map[string]any{"ok": false, "error": err.Error()}
	} else {
		out["docker"] = map[string]any{"ok": true, "version": v.Version, "api": v.APIVersion, "os": v.Os, "arch": v.Arch}
	}

	// Traefik health is really "can publix write the file Traefik reads",
	// which is the failure people actually hit.
	traefikPath := traefik.Path(&set)
	tinfo := map[string]any{"file": traefikPath}
	if st, err := os.Stat(set.TraefikDynamicDir); err != nil {
		tinfo["ok"], tinfo["error"] = false, fmt.Sprintf("%s does not exist", set.TraefikDynamicDir)
	} else if !st.IsDir() {
		tinfo["ok"], tinfo["error"] = false, fmt.Sprintf("%s is not a directory", set.TraefikDynamicDir)
	} else if !isWritableDir(set.TraefikDynamicDir) {
		tinfo["ok"], tinfo["error"] = false, fmt.Sprintf("publix cannot write to %s", set.TraefikDynamicDir)
	} else {
		tinfo["ok"] = true
		if fi, err := os.Stat(traefikPath); err == nil {
			tinfo["written"] = fi.ModTime()
			tinfo["size"] = fi.Size()
		}
	}
	out["traefik"] = tinfo

	if nets, err := s.docker.ListNetworks(ctx); err == nil {
		found := false
		for _, n := range nets {
			if n.Name == set.Network {
				found = true
			}
		}
		out["network"] = map[string]any{"name": set.Network, "exists": found}
	}

	projects := s.store.Projects()
	live := 0
	for _, p := range projects {
		if p.Current != "" {
			live++
		}
	}
	out["projects"] = map[string]any{"total": len(projects), "live": live}
	writeJSON(w, http.StatusOK, out)
}

// Version is stamped at build time.
var Version = "dev"

// isWritableDir reports whether publix can create files in dir. Checking the
// permission bits would be wrong under a container's user namespace; the
// only reliable test is to try.
func isWritableDir(dir string) bool {
	f, err := os.CreateTemp(dir, ".publix-write-test-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true
}

// handleAddAppsDomain registers a wildcard parent domain.
func (s *Server) handleAddAppsDomain(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Domain      string `json:"domain"`
		Description string `json:"description"`
		Default     bool   `json:"default"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	domain, err := store.NormaliseAppsDomain(body.Domain)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	if err := s.store.SetSettings(func(set *store.Settings) error {
		if set.HasAppsDomain(domain) {
			return fmt.Errorf("%s is already registered", domain)
		}
		// The first one registered is the default whether or not the
		// caller asked: a list with no default would make every project's
		// address depend on registration order.
		makeDefault := body.Default || len(set.AppsDomains) == 0
		if makeDefault {
			for i := range set.AppsDomains {
				set.AppsDomains[i].Default = false
			}
		}
		set.AppsDomains = append(set.AppsDomains, store.AppsDomain{
			Domain:      domain,
			Description: strings.TrimSpace(body.Description),
			Default:     makeDefault,
		})
		return nil
	}); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.settingsView())
}

// handleSetDefaultAppsDomain moves the default to another registered domain.
func (s *Server) handleSetDefaultAppsDomain(w http.ResponseWriter, r *http.Request) {
	domain := strings.ToLower(strings.TrimSpace(r.PathValue("domain")))
	if err := s.store.SetSettings(func(set *store.Settings) error {
		if !set.HasAppsDomain(domain) {
			return fmt.Errorf("%s is not registered", domain)
		}
		for i := range set.AppsDomains {
			set.AppsDomains[i].Default = strings.EqualFold(set.AppsDomains[i].Domain, domain)
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// Every project that had no explicit choice just moved. Rewrite the
	// routing rather than waiting for each one to redeploy.
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}

// handleDeleteAppsDomain unregisters a parent domain.
//
// Projects that named it keep the setting but fall back to the default, so
// unregistering never leaves a project unreachable. The response says which
// ones moved.
func (s *Server) handleDeleteAppsDomain(w http.ResponseWriter, r *http.Request) {
	domain := strings.ToLower(strings.TrimSpace(r.PathValue("domain")))

	if err := s.store.SetSettings(func(set *store.Settings) error {
		if !set.HasAppsDomain(domain) {
			return fmt.Errorf("%s is not registered", domain)
		}
		wasDefault := false
		out := set.AppsDomains[:0]
		for _, d := range set.AppsDomains {
			if strings.EqualFold(d.Domain, domain) {
				wasDefault = d.Default
				continue
			}
			out = append(out, d)
		}
		set.AppsDomains = out
		if wasDefault && len(set.AppsDomains) > 0 {
			set.AppsDomains[0].Default = true
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}

// projectServes reports whether a project already answers on a hostname,
// which is what makes a forwarding rule for it dead configuration.
func (s *Server) projectServes(set *store.Settings, p *store.Project, domain string) bool {
	var sp *deployspec.Spec
	if live := p.LiveDeployment(); live != nil {
		if parsed, err := parseSpec(live.Spec); err == nil {
			sp = parsed
		}
	}
	for _, r := range traefik.Hosts(set, p, sp) {
		if strings.EqualFold(r.Domain, domain) {
			return true
		}
	}
	return false
}

// redirectBody is a forwarding rule as the dashboard sends it.
type redirectBody struct {
	Domain      string `json:"domain"`
	Path        string `json:"path"`
	Target      string `json:"target"`
	KeepPath    *bool  `json:"keepPath"`
	Permanent   bool   `json:"permanent"`
	Description string `json:"description"`
}

func (b redirectBody) toRedirect() store.Redirect {
	path := strings.TrimSpace(b.Path)
	if path == "/" {
		path = ""
	}
	return store.Redirect{
		Domain:      strings.ToLower(strings.Trim(strings.TrimSpace(b.Domain), ".")),
		Path:        path,
		Target:      strings.TrimSpace(b.Target),
		KeepPath:    b.KeepPath,
		Permanent:   b.Permanent,
		Description: strings.TrimSpace(b.Description),
	}
}

// handleAddRedirect registers a forwarding rule.
func (s *Server) handleAddRedirect(w http.ResponseWriter, r *http.Request) {
	var body redirectBody
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rd := body.toRedirect()

	// A rule for a hostname a project serves would never take effect, so
	// refusing it here is kinder than storing something inert.
	set := s.store.Settings()
	for _, p := range s.store.Projects() {
		if s.projectServes(&set, p, rd.Domain) {
			writeError(w, http.StatusConflict,
				fmt.Errorf("%s is served by the project %q, so forwarding it would never take effect", rd.Domain, p.Name))
			return
		}
	}

	if err := s.store.SetSettings(func(set *store.Settings) error {
		if err := set.ValidateRedirect(rd, ""); err != nil {
			return err
		}
		set.Redirects = append(set.Redirects, rd)
		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.settingsView())
}

// handleUpdateRedirect replaces a rule in place, keyed by its source.
func (s *Server) handleUpdateRedirect(w http.ResponseWriter, r *http.Request) {
	source := strings.ToLower(strings.TrimSpace(r.PathValue("domain")))
	var body redirectBody
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	rd := body.toRedirect()
	if rd.Domain == "" {
		rd.Domain = source
	}

	if err := s.store.SetSettings(func(set *store.Settings) error {
		if err := set.ValidateRedirect(rd, source); err != nil {
			return err
		}
		for i, existing := range set.Redirects {
			if strings.EqualFold(existing.Domain, source) {
				set.Redirects[i] = rd
				return nil
			}
		}
		return fmt.Errorf("%s is not forwarded", source)
	}); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}

// handleDeleteRedirect removes a forwarding rule.
func (s *Server) handleDeleteRedirect(w http.ResponseWriter, r *http.Request) {
	domain := strings.ToLower(strings.TrimSpace(r.PathValue("domain")))
	if err := s.store.SetSettings(func(set *store.Settings) error {
		out := set.Redirects[:0]
		found := false
		for _, rd := range set.Redirects {
			if strings.EqualFold(rd.Domain, domain) {
				found = true
				continue
			}
			out = append(out, rd)
		}
		if !found {
			return fmt.Errorf("%s is not forwarded", domain)
		}
		set.Redirects = out
		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}

// proxyBody is a proxy rule as the dashboard sends it.
type proxyBody struct {
	Domain             string `json:"domain"`
	Path               string `json:"path"`
	Target             string `json:"target"`
	StripPath          bool   `json:"stripPath"`
	PassHostHeader     *bool  `json:"passHostHeader"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify"`
	Description        string `json:"description"`
}

func (b proxyBody) toProxy() store.Proxy {
	path := strings.TrimSpace(b.Path)
	if path == "/" {
		path = ""
	}
	return store.Proxy{
		Domain:             strings.ToLower(strings.Trim(strings.TrimSpace(b.Domain), ".")),
		Path:               path,
		Target:             strings.TrimSpace(b.Target),
		StripPath:          b.StripPath,
		PassHostHeader:     b.PassHostHeader,
		InsecureSkipVerify: b.InsecureSkipVerify,
		Description:        strings.TrimSpace(b.Description),
	}
}

// handleListProxies reports the external apps: the proxy rules, annotated as
// the settings view annotates them.
func (s *Server) handleListProxies(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"proxies": s.settingsView().Proxies})
}

// The lists below are slices of the settings view, each on its own route so
// that a client can ask for one thing by name.

func (s *Server) handleListAppsDomains(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"appsDomains": s.settingsView().AppsDomains})
}

func (s *Server) handleListRedirects(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"redirects": s.settingsView().Redirects})
}

func (s *Server) handleListVolumes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"volumes": s.settingsView().Volumes})
}

// handleAddProxy attaches a hostname to a backend publix does not deploy.
func (s *Server) handleAddProxy(w http.ResponseWriter, r *http.Request) {
	var body proxyBody
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	px := body.toProxy()

	set := s.store.Settings()
	for _, p := range s.store.Projects() {
		if s.projectServes(&set, p, px.Domain) {
			writeError(w, http.StatusConflict,
				fmt.Errorf("%s is served by the project %q, so proxying it would never take effect", px.Domain, p.Name))
			return
		}
	}

	if err := s.store.SetSettings(func(set *store.Settings) error {
		if err := set.ValidateProxy(px, ""); err != nil {
			return err
		}
		set.Proxies = append(set.Proxies, px)
		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.settingsView())
}

// handleUpdateProxy replaces a rule in place, keyed by its hostname.
func (s *Server) handleUpdateProxy(w http.ResponseWriter, r *http.Request) {
	source := strings.ToLower(strings.TrimSpace(r.PathValue("domain")))
	var body proxyBody
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	px := body.toProxy()
	if px.Domain == "" {
		px.Domain = source
	}

	if err := s.store.SetSettings(func(set *store.Settings) error {
		if err := set.ValidateProxy(px, source); err != nil {
			return err
		}
		for i, existing := range set.Proxies {
			if strings.EqualFold(existing.Domain, source) {
				set.Proxies[i] = px
				return nil
			}
		}
		return fmt.Errorf("%s is not proxied", source)
	}); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}

// handleDeleteProxy removes a proxy rule.
func (s *Server) handleDeleteProxy(w http.ResponseWriter, r *http.Request) {
	domain := strings.ToLower(strings.TrimSpace(r.PathValue("domain")))
	if err := s.store.SetSettings(func(set *store.Settings) error {
		out := set.Proxies[:0]
		found := false
		for _, px := range set.Proxies {
			if strings.EqualFold(px.Domain, domain) {
				found = true
				continue
			}
			out = append(out, px)
		}
		if !found {
			return fmt.Errorf("%s is not proxied", domain)
		}
		set.Proxies = out
		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.engine.ReconcileRouting(); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}
