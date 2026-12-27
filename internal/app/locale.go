package app

import (
	"html/template"
	"net/http"
	"slices"
	"strings"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/progress"
	"golang.org/x/text/language"
)

const languageCookie = "cktrain_lang"

func preferenceCookie(locale string) *http.Cookie {
	return &http.Cookie{
		Name: languageCookie, Value: locale, Path: "/", MaxAge: 365 * 24 * 60 * 60,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	}
}

func translate(locale, english, german string) string {
	if locale == "de" {
		return german
	}
	return english
}

func parseTemplates() (*template.Template, error) {
	return template.New("pages").Funcs(template.FuncMap{"tr": translate}).ParseFS(embeddedFiles, "templates/*.html")
}

func (s *Server) languages() []string {
	if len(s.config.EnabledLocales) == 0 || slices.Contains(s.config.EnabledLocales, "de") {
		return []string{"de", "en"}
	}
	return []string{"en"}
}

type localeChoice struct {
	active   string
	fallback string
}

func (s *Server) requestLocale(w http.ResponseWriter, r *http.Request) localeChoice {
	enabled := s.languages()
	fallback := s.config.DefaultLocale
	if !slices.Contains(enabled, fallback) {
		fallback = "en"
	}
	selected := fallback
	explicit := r.URL.Query().Get("lang")
	cookie, err := r.Cookie(languageCookie)
	switch {
	case slices.Contains(enabled, explicit):
		selected = explicit
		if r.Method == http.MethodGet && (r.URL.Path == "/" || strings.HasPrefix(r.URL.Path, "/challenges")) {
			cookie := preferenceCookie(selected) //nolint:gosec // Secure is relaxed on purpose for plain-HTTP loopback; see the note below.
			// CK-Train serves plain HTTP on loopback, where browsers such as Safari
			// drop Secure cookies. Only this non-sensitive language preference
			// may be persisted there without TLS.
			host, _ := splitHostPortWithDefault(r.Host, requestScheme(r))
			if r.TLS == nil && isLoopbackHost(host) {
				cookie.Secure = false
			}
			http.SetCookie(w, cookie)
		}
	case err == nil && slices.Contains(enabled, cookie.Value):
		selected = cookie.Value
	default:
		tags, _, _ := language.ParseAcceptLanguage(strings.Join(r.Header.Values("Accept-Language"), ","))
		for _, tag := range tags {
			base, _, _ := tag.Raw()
			if code := base.String(); slices.Contains(enabled, code) {
				selected = code
				break
			}
		}
	}
	w.Header().Set("Content-Language", selected)
	w.Header().Add("Vary", "Accept-Language, Cookie")
	return localeChoice{active: selected, fallback: fallback}
}

func (l localeChoice) text(values challenges.LocalizedText, original string) string {
	for _, key := range []string{l.active, l.fallback, "en"} {
		if v := values[key]; strings.TrimSpace(v) != "" {
			return v
		}
	}
	return original
}

// Copy the slices whose elements change. Other requests share the registry.
func (l localeChoice) challenge(c challenges.Challenge) challenges.Challenge {
	switch c.Metadata.Difficulty {
	case "beginner":
		c.Metadata.Difficulty = translate(l.active, "Beginner", "Einstieg")
	case "intermediate":
		c.Metadata.Difficulty = translate(l.active, "Intermediate", "Fortgeschritten")
	case "advanced":
		c.Metadata.Difficulty = translate(l.active, "Advanced", "Profi")
	}
	c.Metadata.Title = l.text(c.Metadata.TitleI18n, c.Metadata.Title)
	c.Spec.Summary = l.text(c.Spec.SummaryI18n, c.Spec.Summary)
	for _, key := range []string{l.active, l.fallback, "en"} {
		if steps := c.Spec.InstructionsI18n[key]; len(steps) > 0 {
			c.Spec.Instructions = steps
			break
		}
	}
	c.Spec.Hints = slices.Clone(c.Spec.Hints)
	for i := range c.Spec.Hints {
		h := &c.Spec.Hints[i]
		h.Title = l.text(h.TitleI18n, h.Title)
	}
	return c
}

func (l localeChoice) results(c challenges.Challenge, results []progress.CheckResult) []progress.CheckResult {
	if len(results) == 0 {
		return results
	}
	messages := make(map[string]challenges.LocalizedText, len(c.Spec.Checks))
	for _, check := range c.Spec.Checks {
		messages[check.ID] = check.MessageI18n
	}
	out := slices.Clone(results)
	for i := range out {
		out[i].Message = l.text(messages[out[i].ID], out[i].Message)
	}
	return out
}
