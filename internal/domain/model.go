// Package domain trägt die Begriffe und Regeln der Schichtplanung.
//
// Hier steht, was ein Tag, eine Schicht und ein Feiertag sind und was ein
// Wunsch der Oberfläche auslöst. Das Paket liest keine Datenbank, schreibt
// keine Antwort und kennt kein HTTP - es rechnet nur. Deshalb lässt es sich
// ohne Gerüst prüfen, und deshalb hängt alles andere von ihm ab und nicht
// umgekehrt.
package domain

import (
	"regexp"
	"strings"
	"time"
)

// ── Data structures ───────────────────────────────────────────────────────────

type Employee struct {
	Name  string            `json:"name"`
	Team  string            `json:"team"`
	Color string            `json:"color"`
	Icon  string            `json:"icon"`
	Prefs map[string]string `json:"prefs"`
}

// DaySlot hält die Einträge eines Tages. Diese Fassung plant nur Schichten:
// Abwesenheiten (Urlaub, Krank, Elternzeit, Sonderurlaub) kommen nicht mehr
// vor. Vorhandene Zeilen dieser Art bleiben in der Datenbank liegen, werden
// aber nirgends mehr gelesen oder geschrieben.
type DaySlot struct {
	Frueh           []string `json:"frueh"`
	Normal          []string `json:"normal"`
	Spaet           []string `json:"spaet"`
	Rufbereitschaft []string `json:"rufbereitschaft"`
}

type SollBesetzung struct {
	Frueh           int `json:"frueh"`
	Normal          int `json:"normal"`
	Spaet           int `json:"spaet"`
	Rufbereitschaft int `json:"rufbereitschaft"`
}

type CustomHoliday struct {
	Date    string `json:"date"`
	Name    string `json:"name"`
	Country string `json:"country"`
}

// Template hält je Person und Wochentag (0 = Montag) die Schicht, die der
// Autoplan dort einträgt.
type Template map[string]map[string]string

type AppData struct {
	Mitarbeiter    []Employee          `json:"mitarbeiter"`
	Schichten      map[string]DaySlot  `json:"schichten"`
	Notizen        map[string]string   `json:"notizen"`
	Soll           SollBesetzung       `json:"soll"`
	CustomHolidays []CustomHoliday     `json:"custom_holidays"`
	Templates      map[string]Template `json:"templates"`
	RufKW          map[string]any      `json:"ruf_kw"`
}

func DefaultData() AppData {
	return AppData{
		Mitarbeiter:    []Employee{},
		Schichten:      map[string]DaySlot{},
		Notizen:        map[string]string{},
		Soll:           SollBesetzung{Frueh: 1, Normal: 0, Spaet: 1, Rufbereitschaft: 1},
		CustomHolidays: []CustomHoliday{},
		Templates:      map[string]Template{},
		RufKW:          map[string]any{},
	}
}

func EmptySlot() DaySlot {
	return DaySlot{
		Frueh:           []string{},
		Normal:          []string{},
		Spaet:           []string{},
		Rufbereitschaft: []string{},
	}
}

// Normalize füllt auf, was eine ältere oder von Hand bearbeitete Datei
// vermissen lässt - damit niemand weiter oben mit nil-Karten rechnen muss.
//
// Das Soll bleibt unberührt: hier lässt sich "überall 0" nicht mehr von "nicht
// angegeben" unterscheiden. Wer einen Plan einliest, beginnt deshalb mit
// DefaultData - dann bleibt die Vorgabe nur stehen, wo die Datei nichts sagt.
func Normalize(d *AppData) {
	if d.Schichten == nil {
		d.Schichten = map[string]DaySlot{}
	}
	if d.Notizen == nil {
		d.Notizen = map[string]string{}
	}
	if d.CustomHolidays == nil {
		d.CustomHolidays = []CustomHoliday{}
	}
	if d.Templates == nil {
		d.Templates = map[string]Template{}
	}
	if d.Mitarbeiter == nil {
		d.Mitarbeiter = []Employee{}
	}
	d.RufKW = UnwrapRufKW(d.RufKW)

	// Namenlose Mitarbeiter und doppelte Namen wieder heraussieben. Eine
	// eingelesene Sicherung kann von Hand bearbeitet worden sein.
	gesehen := map[string]bool{}
	sauber := d.Mitarbeiter[:0]
	for _, m := range d.Mitarbeiter {
		m.Name = strings.TrimSpace(m.Name)
		if m.Name == "" || gesehen[m.Name] {
			continue
		}
		gesehen[m.Name] = true
		if m.Color == "" {
			m.Color = "#4a9eff"
		}
		if m.Prefs == nil {
			m.Prefs = map[string]string{}
		}
		sauber = append(sauber, m)
	}
	d.Mitarbeiter = sauber

	// Tage, die es nicht gibt, fliegen raus - sie waeren im Kalender nie
	// wieder zu sehen.
	for key := range d.Schichten {
		if !IstTagesschluessel(key) {
			delete(d.Schichten, key)
		}
	}
	for key := range d.Notizen {
		if !IstTagesschluessel(key) {
			delete(d.Notizen, key)
		}
	}
}

// UnwrapRufKW holt Wochenpläne wieder heraus, die eine ältere Fassung eine
// Ebene zu tief als {"ruf_kw": {...}} abgelegt hat. Liefert nie nil.
func UnwrapRufKW(m map[string]any) map[string]any {
	for len(m) == 1 {
		inner, ok := m["ruf_kw"].(map[string]any)
		if !ok {
			break
		}
		m = inner
	}
	if m == nil {
		return map[string]any{}
	}
	return m
}

// ── Slot helpers ──────────────────────────────────────────────────────────────

// ShiftChange ist ein einzelner Eintrag, der angelegt oder entfernt wird.
type ShiftChange struct {
	Date  string
	Shift string
	Name  string
}

// ChangeEntry ist eine Zeile des Änderungsverlaufs.
type ChangeEntry struct {
	Time   string `json:"time"`
	Action string `json:"action"`
	Detail string `json:"detail"`
}

// datumMuster ist die Schreibweise, in der jeder Tagesschlüssel steht.
var datumMuster = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// Jahre, in denen ein Schichtplan plausibel ist. Alles davor oder danach ist
// ein Tippfehler - "0000-01-01" ist für die Zeitrechnung ein gültiger Tag, für
// einen Dienstplan nicht.
const (
	ErstesJahr  = 1970
	LetztesJahr = 2200
)

// IstTagesschluessel sagt, ob s ein Tag ist, den es wirklich gibt und den ein
// Dienstplan meinen kann.
//
// Nicht nur die Form zählt: "2026-02-31" hat die richtige Gestalt, meint aber
// keinen Tag. Ohne diese Prüfung landen solche Schlüssel in der Datenbank und
// tauchen im Kalender nie wieder auf - unsichtbar und nicht mehr löschbar.
func IstTagesschluessel(s string) bool {
	if !datumMuster.MatchString(s) {
		return false
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil || t.Format("2006-01-02") != s {
		return false
	}
	return IstPlausiblesJahr(t.Year())
}

// IstPlausiblesJahr grenzt ab, für welche Jahre geplant werden kann.
func IstPlausiblesJahr(jahr int) bool {
	return jahr >= ErstesJahr && jahr <= LetztesJahr
}

// NurEchteTage siebt aus einer Liste die Schlüssel heraus, die keinen Tag
// meinen, und behält die Reihenfolge.
func NurEchteTage(dates []string) []string {
	raus := make([]string, 0, len(dates))
	for _, d := range dates {
		if IstTagesschluessel(d) {
			raus = append(raus, d)
		}
	}
	return raus
}
