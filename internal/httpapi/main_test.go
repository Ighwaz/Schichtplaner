package httpapi

import (
	"os"
	"path/filepath"
	"schichtplaner/internal/config"
	"testing"
)

// UseFolder merkt sich den Ordner in der Konfiguration. Ohne diese Umleitung
// schriebe ein Test, der es ruft, in das echte Benutzerprofil - und die
// Anwendung öffnete beim nächsten Start einen gelöschten Wegwerfordner.
func TestMain(m *testing.M) {
	ordner, err := os.MkdirTemp("", "schichtplaner-test")
	if err != nil {
		panic(err)
	}
	config.Path = func() string { return filepath.Join(ordner, "config.json") }
	code := m.Run()
	os.RemoveAll(ordner)
	os.Exit(code)
}

func TestOrdnerwechselBleibtAusDemBenutzerprofil(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("kein Benutzerprofil")
	}
	if rel, err := filepath.Rel(home, config.Path()); err == nil && rel == ".schichtplaner_config.json" {
		t.Fatalf("Tests schreiben in das echte Profil: %s", config.Path())
	}
}
