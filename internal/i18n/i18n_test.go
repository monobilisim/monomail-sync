package i18n

import (
	"strings"
	"testing"
)

func TestLocalizer_BasicLanguages(t *testing.T) {
	en := New("en")
	if en.Lang() != "en" {
		t.Fatalf("en.Lang() = %q, want en", en.Lang())
	}
	if got := en.T("login.sign_in"); got != "Sign In" {
		t.Errorf("en login.sign_in = %q, want Sign In", got)
	}
	if got := en.T("steps.syncing"); got != "Transferring Messages" {
		t.Errorf("en steps.syncing = %q", got)
	}

	tr := New("tr")
	if tr.Lang() != "tr" {
		t.Fatalf("tr.Lang() = %q, want tr", tr.Lang())
	}
	if got := tr.T("login.sign_in"); got != "Giriş Yap" {
		t.Errorf("tr login.sign_in = %q, want Giriş Yap", got)
	}
	if got := tr.T("layout_nav.domains"); got != "Alan Adları" {
		t.Errorf("tr layout_nav.domains = %q, want Alan Adları", got)
	}
	if got := tr.T("steps.syncing"); got != "İletiler Aktarılıyor" {
		t.Errorf("tr steps.syncing = %q", got)
	}

	fallback := New("fr")
	if fallback.Lang() != "en" {
		t.Errorf("unsupported lang should normalize to en, got %q", fallback.Lang())
	}
}

func TestKeyParityAndNonEmptyValues(t *testing.T) {
	enSections := Sections("en")
	trSections := Sections("tr")

	requiredSections := []string{
		"common", "layout_nav", "login", "index", "domains", "admin", "steps", "errors", "notify",
	}
	for _, sec := range requiredSections {
		if _, ok := enSections[sec]; !ok {
			t.Errorf("English missing required section %q", sec)
		}
		if _, ok := trSections[sec]; !ok {
			t.Errorf("Turkish missing required section %q", sec)
		}
	}

	for sec, enKV := range enSections {
		trKV, ok := trSections[sec]
		if !ok {
			t.Errorf("Turkish missing section %q", sec)
			continue
		}
		for k, enVal := range enKV {
			if strings.TrimSpace(enVal) == "" {
				t.Errorf("English %s.%s is empty", sec, k)
			}
			trVal, exists := trKV[k]
			if !exists {
				t.Errorf("Turkish missing key %s.%s", sec, k)
				continue
			}
			if strings.TrimSpace(trVal) == "" {
				t.Errorf("Turkish %s.%s is empty", sec, k)
			}
		}
		for k := range trKV {
			if _, exists := enKV[k]; !exists {
				t.Errorf("English missing key %s.%s (present in Turkish)", sec, k)
			}
		}
	}
}

func TestTurkishUTF8Integrity(t *testing.T) {
	trMap := Map("tr")
	mustContainTurkishChars := map[string]string{
		"layout_nav.workspace":         "Taşıma",
		"layout_nav.domains":           "Alan Adları",
		"layout_nav.admin":             "Güvenlik",
		"layout_nav.logout":            "Çıkış",
		"index.tab_single":             "Taşıma",
		"index.validate":               "Doğrula",
		"index.bulk_retry":             "Yeniden Başlat",
		"steps.validating":             "Doğrulanıyor",
		"steps.connecting":             "Bağlanılıyor",
		"errors.cat_auth":              "Doğrulama",
		"errors.hint_tls":              "başarısız",
		"admin.password_section":       "Değiştir",
		"domains.activate":             "Aktif",
		"common.skip_tls_verify_hint":  "iç",
	}

	for key, substr := range mustContainTurkishChars {
		val, ok := trMap[key]
		if !ok {
			t.Errorf("missing Turkish key %q", key)
			continue
		}
		if !strings.Contains(val, substr) {
			t.Errorf("Turkish %q = %q does not contain expected UTF-8 fragment %q", key, val, substr)
		}
	}

	// Ensure no ASCII-ized Turkish leaks in Turkish dictionary.
	asciiTypos := []string{"cagri", "gonder", "islemler", "dogrula", "baglan", "baslat", "sifirla", "degistir", "guvenlik", "cikis"}
	for key, val := range trMap {
		lower := strings.ToLower(val)
		for _, bad := range asciiTypos {
			if strings.Contains(lower, bad) {
				t.Errorf("Turkish %q = %q contains ASCII-ized Turkish %q", key, val, bad)
			}
		}
	}
}

func TestStepAndErrorHelpers(t *testing.T) {
	phases := []string{"queued", "validating", "connecting", "scanning", "syncing", "verifying", "completed", "failed", "cancelled"}
	for _, lang := range SupportedLanguages() {
		for _, p := range phases {
			got := StepLabel(lang, p)
			if got == "" || got == "steps."+p || got == p {
				t.Errorf("StepLabel(%q, %q) = %q, expected localized label", lang, p, got)
			}
		}
	}

	cats := []string{"auth", "tls", "network", "quota", "system", "unknown"}
	for _, lang := range SupportedLanguages() {
		for _, c := range cats {
			lbl := ErrorCategoryLabel(lang, c)
			hint := ErrorHint(lang, c)
			if lbl == "" || strings.HasPrefix(lbl, "errors.") {
				t.Errorf("ErrorCategoryLabel(%q, %q) = %q", lang, c, lbl)
			}
			if hint == "" || strings.HasPrefix(hint, "errors.") {
				t.Errorf("ErrorHint(%q, %q) = %q", lang, c, hint)
			}
		}
	}

	if got := ErrorCategoryLabel("tr", ""); got != ErrorCategoryLabel("tr", "unknown") {
		t.Errorf("empty category should fall back to unknown, got %q", got)
	}
	if got := T("en", "nonexistent.key"); got != "nonexistent.key" {
		t.Errorf("missing key should return key itself, got %q", got)
	}
}

func TestMapReturnsDefensiveCopy(t *testing.T) {
	m1 := Map("en")
	m1["login.sign_in"] = "MUTATED"
	m2 := Map("en")
	if m2["login.sign_in"] != "Sign In" {
		t.Errorf("Map should return a copy, got %q", m2["login.sign_in"])
	}
}
