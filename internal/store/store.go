// Package store hält den Schichtplan in einer SQLite-Datei im Datenordner.
//
// Das Paket kennt die Begriffe aus domain, aber weder HTTP noch die
// Oberfläche. Jede Schreiboperation läuft in einer Transaktion und schreibt
// eine Zeile in den Änderungsverlauf.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"schichtplaner/internal/domain"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// DBFileName ist der Name der Datenbankdatei im Datenordner.
	DBFileName = "schichtplan.db"
	// legacyFileName ist der Plan älterer Fassungen. Er wandert einmal in die
	// Datenbank und wird danach nicht mehr geschrieben.
	legacyFileName = "schichtplan_daten.json"
)

// journalMode: kein WAL. Die Zugriffe sind ohnehin aufgereiht (Server.mu), und
// ein Rollback-Journal hält die Daten in EINER Datei - wer den Ordner sichert,
// erwischt sonst leicht nur schichtplan.db ohne das -wal daneben.
var journalMode = "DELETE"

// Store hält den Schichtplan in einer SQLite-Datei im Datenordner. Jeder
// Schreibvorgang läuft in einer Transaktion und rührt nur die betroffenen
// Zeilen an; jede Änderung landet zusätzlich im Änderungsverlauf.
type Store struct {
	db     *sql.DB
	folder string
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS employees (
	name  TEXT PRIMARY KEY,
	team  TEXT NOT NULL DEFAULT '',
	color TEXT NOT NULL DEFAULT '',
	icon  TEXT NOT NULL DEFAULT '',
	prefs TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS shifts (
	date  TEXT NOT NULL,
	shift TEXT NOT NULL,
	name  TEXT NOT NULL,
	PRIMARY KEY (date, shift, name)
);
CREATE INDEX IF NOT EXISTS shifts_by_date ON shifts(date);
CREATE INDEX IF NOT EXISTS shifts_by_name ON shifts(name);
CREATE TABLE IF NOT EXISTS notes (
	date TEXT PRIMARY KEY,
	text TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS custom_holidays (
	date    TEXT NOT NULL,
	name    TEXT NOT NULL,
	country TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (date, name)
);
CREATE TABLE IF NOT EXISTS templates (
	name TEXT PRIMARY KEY,
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS ruf_kw (
	kw    TEXT PRIMARY KEY,
	names TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS changelog (
	id     INTEGER PRIMARY KEY AUTOINCREMENT,
	ts     TEXT NOT NULL,
	action TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT ''
);
`

// ── Open / close ──────────────────────────────────────────────────────────────

// Open öffnet die Datenbank im angegebenen Ordner und legt das Schema an,
// falls es noch fehlt. Ein Plan aus einer älteren Fassung wird dabei einmalig
// übernommen.
func Open(ctx context.Context, folder string) (*Store, error) {
	path := filepath.Join(folder, DBFileName)
	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=journal_mode(" + journalMode + ")&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Eine Verbindung genügt und hält Schreiber davon ab, sich gegenseitig auf
	// die Füße zu treten.
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("Datenbank %s: %w", path, err)
	}
	if _, err := db.ExecContext(ctx, schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("Schema anlegen: %w", err)
	}
	s := &Store{db: db, folder: folder}
	if err := s.importLegacyJSON(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Path nennt die Datei, in der der Plan liegt - die Oberfläche zeigt sie in
// der Fußleiste an.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return filepath.Join(s.folder, DBFileName)
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// importLegacyJSON übernimmt eine vorhandene schichtplan_daten.json in die
// Datenbank, aber nur in eine leere - eine bestehende wird nie überschrieben.
func (s *Store) importLegacyJSON(ctx context.Context) error {
	var setting string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='json_imported'`).Scan(&setting)
	if err == nil {
		return nil
	}
	if err != sql.ErrNoRows {
		return err
	}
	var rows int
	if err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM employees) + (SELECT COUNT(*) FROM shifts)`).Scan(&rows); err != nil {
		return err
	}
	if rows > 0 {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(s.folder, legacyFileName))
	if err != nil {
		return nil // no legacy file, nothing to do
	}
	d := domain.DefaultData()
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("%s ist kein gültiges JSON: %w", legacyFileName, err)
	}
	domain.Normalize(&d)
	if err := s.ReplaceAll(ctx, d, "import:json"); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ('json_imported', ?)`, timestamp())
	return err
}

func timestamp() string { return time.Now().Format(time.RFC3339) }

// plural setzt eine Anzahl mit dem passenden Wort, etwa "1 Eintrag".
func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// ── Reading ───────────────────────────────────────────────────────────────────

// Load setzt den ganzen Plan in der Form zusammen, die die Oberfläche erwartet.
func (s *Store) Load(ctx context.Context) (domain.AppData, error) {
	d := domain.DefaultData()

	rows, err := s.db.QueryContext(ctx, `SELECT name, team, color, icon, prefs FROM employees ORDER BY rowid`)
	if err != nil {
		return d, err
	}
	for rows.Next() {
		var m domain.Employee
		var prefs string
		if err := rows.Scan(&m.Name, &m.Team, &m.Color, &m.Icon, &prefs); err != nil {
			rows.Close()
			return d, err
		}
		m.Prefs = map[string]string{}
		json.Unmarshal([]byte(prefs), &m.Prefs)
		d.Mitarbeiter = append(d.Mitarbeiter, m)
	}
	if err := closeRows(rows); err != nil {
		return d, err
	}

	rows, err = s.db.QueryContext(ctx, `SELECT date, shift, name FROM shifts ORDER BY rowid`)
	if err != nil {
		return d, err
	}
	for rows.Next() {
		var date, shift, name string
		if err := rows.Scan(&date, &shift, &name); err != nil {
			rows.Close()
			return d, err
		}
		slot := domain.SlotFor(&d, date)
		domain.AddToSlot(&slot, shift, name)
		d.Schichten[date] = slot
	}
	if err := closeRows(rows); err != nil {
		return d, err
	}

	rows, err = s.db.QueryContext(ctx, `SELECT date, text FROM notes`)
	if err != nil {
		return d, err
	}
	for rows.Next() {
		var date, text string
		if err := rows.Scan(&date, &text); err != nil {
			rows.Close()
			return d, err
		}
		d.Notizen[date] = text
	}
	if err := closeRows(rows); err != nil {
		return d, err
	}

	if d.CustomHolidays, err = s.CustomHolidays(ctx); err != nil {
		return d, err
	}

	rows, err = s.db.QueryContext(ctx, `SELECT name, data FROM templates ORDER BY name`)
	if err != nil {
		return d, err
	}
	for rows.Next() {
		var name, data string
		if err := rows.Scan(&name, &data); err != nil {
			rows.Close()
			return d, err
		}
		t := domain.Template{}
		json.Unmarshal([]byte(data), &t)
		d.Templates[name] = t
	}
	if err := closeRows(rows); err != nil {
		return d, err
	}

	if d.RufKW, err = s.RufKW(ctx); err != nil {
		return d, err
	}

	var soll string
	switch err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='soll'`).Scan(&soll); err {
	case nil:
		json.Unmarshal([]byte(soll), &d.Soll)
	case sql.ErrNoRows:
	default:
		return d, err
	}
	domain.Normalize(&d)
	return d, nil
}

func closeRows(rows *sql.Rows) error {
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	return rows.Close()
}

// Day liefert die Einträge eines einzelnen Tages.
func (s *Store) Day(ctx context.Context, date string) (domain.DaySlot, error) {
	slot := domain.EmptySlot()
	rows, err := s.db.QueryContext(ctx, `SELECT shift, name FROM shifts WHERE date = ? ORDER BY rowid`, date)
	if err != nil {
		return slot, err
	}
	for rows.Next() {
		var shift, name string
		if err := rows.Scan(&shift, &name); err != nil {
			rows.Close()
			return slot, err
		}
		domain.AddToSlot(&slot, shift, name)
	}
	return slot, closeRows(rows)
}

// Team liefert das Team eines Mitarbeiters - "" bei unbekanntem Namen.
func (s *Store) Team(ctx context.Context, name string) (string, error) {
	var team string
	err := s.db.QueryRowContext(ctx, `SELECT team FROM employees WHERE name = ?`, name).Scan(&team)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return team, err
}

func (s *Store) Employees(ctx context.Context) ([]domain.Employee, error) {
	d, err := s.Load(ctx)
	return d.Mitarbeiter, err
}

func (s *Store) CustomHolidays(ctx context.Context) ([]domain.CustomHoliday, error) {
	out := []domain.CustomHoliday{}
	rows, err := s.db.QueryContext(ctx, `SELECT date, name, country FROM custom_holidays ORDER BY date, name`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var ch domain.CustomHoliday
		if err := rows.Scan(&ch.Date, &ch.Name, &ch.Country); err != nil {
			rows.Close()
			return out, err
		}
		out = append(out, ch)
	}
	return out, closeRows(rows)
}

func (s *Store) RufKW(ctx context.Context) (map[string]any, error) {
	out := map[string]any{}
	rows, err := s.db.QueryContext(ctx, `SELECT kw, names FROM ruf_kw ORDER BY kw`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var kw, names string
		if err := rows.Scan(&kw, &names); err != nil {
			rows.Close()
			return out, err
		}
		var v any
		if json.Unmarshal([]byte(names), &v) == nil {
			out[kw] = v
		}
	}
	return out, closeRows(rows)
}

// ── Writing ───────────────────────────────────────────────────────────────────

// tx führt fn in einer Transaktion aus und schreibt eine Zeile in den
// Änderungsverlauf.
func (s *Store) tx(ctx context.Context, action, detail string, fn func(*sql.Tx) error) error {
	t, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: Transaktion beginnen: %w", action, err)
	}
	if err := fn(t); err != nil {
		t.Rollback()
		// Der Vorgang steht vorne, damit die Meldung im Fenster sagt, woran
		// es lag: "schicht:add: ..." statt nur "no such column".
		return fmt.Errorf("%s: %w", action, err)
	}
	if action != "" {
		if _, err := t.ExecContext(ctx, `INSERT INTO changelog (ts, action, detail) VALUES (?, ?, ?)`,
			timestamp(), action, detail); err != nil {
			t.Rollback()
			return err
		}
	}
	return t.Commit()
}

// ReplaceAll überschreibt den gesamten Inhalt - benutzt von Import, Snapshot
// und der einmaligen Übernahme der alten JSON-Datei.
func (s *Store) ReplaceAll(ctx context.Context, d domain.AppData, action string) error {
	detail := plural(len(d.Mitarbeiter), "Mitarbeiter", "Mitarbeiter") + ", " + plural(len(d.Schichten), "Tag", "Tage")
	return s.tx(ctx, action, detail, func(t *sql.Tx) error {
		for _, table := range []string{"employees", "shifts", "notes", "custom_holidays", "templates", "ruf_kw"} {
			if _, err := t.Exec("DELETE FROM " + table); err != nil {
				return err
			}
		}
		for _, m := range d.Mitarbeiter {
			if err := insertEmployee(t, m); err != nil {
				return err
			}
		}
		for date, slot := range d.Schichten {
			if err := insertDay(t, date, slot); err != nil {
				return err
			}
		}
		for date, text := range d.Notizen {
			if _, err := t.Exec(`INSERT INTO notes (date, text) VALUES (?, ?)`, date, text); err != nil {
				return err
			}
		}
		for _, ch := range d.CustomHolidays {
			if _, err := t.Exec(`INSERT OR REPLACE INTO custom_holidays (date, name, country) VALUES (?, ?, ?)`,
				ch.Date, ch.Name, ch.Country); err != nil {
				return err
			}
		}
		for name, tmpl := range d.Templates {
			if err := insertTemplate(t, name, tmpl); err != nil {
				return err
			}
		}
		for kw, names := range d.RufKW {
			if err := insertRufKW(t, kw, names); err != nil {
				return err
			}
		}
		return setSetting(t, "soll", d.Soll)
	})
}

func insertEmployee(t *sql.Tx, m domain.Employee) error {
	prefs, err := json.Marshal(m.Prefs)
	if err != nil {
		return err
	}
	_, err = t.Exec(`INSERT OR REPLACE INTO employees (name, team, color, icon, prefs) VALUES (?, ?, ?, ?, ?)`,
		m.Name, m.Team, m.Color, m.Icon, string(prefs))
	return err
}

// insertDay schreibt die Einträge eines Tages; der Aufrufer hat ihn vorher
// geleert.
func insertDay(t *sql.Tx, date string, slot domain.DaySlot) error {
	var err error
	domain.ForEachShift(&slot, func(shift string, names *[]string) {
		for _, name := range *names {
			if err != nil {
				return
			}
			_, err = t.Exec(`INSERT OR IGNORE INTO shifts (date, shift, name) VALUES (?, ?, ?)`, date, shift, name)
		}
	})
	return err
}

func insertTemplate(t *sql.Tx, name string, tmpl domain.Template) error {
	data, err := json.Marshal(tmpl)
	if err != nil {
		return err
	}
	_, err = t.Exec(`INSERT OR REPLACE INTO templates (name, data) VALUES (?, ?)`, name, string(data))
	return err
}

func insertRufKW(t *sql.Tx, kw string, names any) error {
	raw, err := json.Marshal(names)
	if err != nil {
		return err
	}
	_, err = t.Exec(`INSERT OR REPLACE INTO ruf_kw (kw, names) VALUES (?, ?)`, kw, string(raw))
	return err
}

func setSetting(t *sql.Tx, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = t.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)`, key, string(raw))
	return err
}

// ── Shifts ────────────────────────────────────────────────────────────────────

// AddShifts legt Einträge an und sagt, wie viele davon neu waren.
func (s *Store) AddShifts(ctx context.Context, action string, changes []domain.ShiftChange) (int, error) {
	added := 0
	err := s.tx(ctx, action, plural(len(changes), "Eintrag", "Einträge"), func(t *sql.Tx) error {
		for _, c := range changes {
			// Unbekannte Schicht oder ein Tag, den es nicht gibt: beides
			// waere eine Zeile, die im Kalender nie auftaucht.
			if domain.SlotField(&domain.DaySlot{}, c.Shift) == nil || !domain.IstTagesschluessel(c.Date) {
				continue
			}
			res, err := t.Exec(`INSERT OR IGNORE INTO shifts (date, shift, name) VALUES (?, ?, ?)`,
				c.Date, c.Shift, c.Name)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				added++
			}
		}
		return nil
	})
	return added, err
}

// RemoveShifts entfernt Einträge und sagt, wie viele davon dastanden.
func (s *Store) RemoveShifts(ctx context.Context, action string, changes []domain.ShiftChange) (int, error) {
	removed := 0
	err := s.tx(ctx, action, plural(len(changes), "Eintrag", "Einträge"), func(t *sql.Tx) error {
		for _, c := range changes {
			res, err := t.Exec(`DELETE FROM shifts WHERE date = ? AND shift = ? AND name = ?`,
				c.Date, c.Shift, c.Name)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				removed++
			}
		}
		return nil
	})
	return removed, err
}

// ReplaceDays überschreibt die genannten Tage mit slot.
func (s *Store) ReplaceDays(ctx context.Context, dates []string, slot domain.DaySlot) error {
	return s.tx(ctx, "tag:ersetzen", plural(len(dates), "Tag", "Tage"), func(t *sql.Tx) error {
		for _, date := range dates {
			if _, err := t.Exec(`DELETE FROM shifts WHERE date = ?`, date); err != nil {
				return err
			}
			if err := insertDay(t, date, slot); err != nil {
				return err
			}
		}
		return nil
	})
}

// MergeDays fügt die Einträge aus slot zu den genannten Tagen hinzu.
func (s *Store) MergeDays(ctx context.Context, dates []string, slot domain.DaySlot) error {
	return s.tx(ctx, "tag:einfügen", plural(len(dates), "Tag", "Tage"), func(t *sql.Tx) error {
		for _, date := range dates {
			if err := insertDay(t, date, slot); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplaceAllShifts tauscht die gesamte Schichttabelle aus - dafür schickt
// Rückgängig/Wiederholen den ganzen Plan zurück.
func (s *Store) ReplaceAllShifts(ctx context.Context, days map[string]domain.DaySlot) error {
	return s.tx(ctx, "snapshot", plural(len(days), "Tag", "Tage"), func(t *sql.Tx) error {
		if _, err := t.Exec(`DELETE FROM shifts`); err != nil {
			return err
		}
		for date, slot := range days {
			if err := insertDay(t, date, slot); err != nil {
				return err
			}
		}
		return nil
	})
}

// ── Employees ─────────────────────────────────────────────────────────────────

func (s *Store) AddEmployee(ctx context.Context, m domain.Employee) error {
	return s.tx(ctx, "mitarbeiter:neu", m.Name, func(t *sql.Tx) error {
		return insertEmployee(t, m)
	})
}

func (s *Store) UpdateEmployee(ctx context.Context, oldName string, m domain.Employee) error {
	return s.tx(ctx, "mitarbeiter:ändern", oldName+" -> "+m.Name, func(t *sql.Tx) error {
		if _, err := t.Exec(`UPDATE employees SET name = ?, team = ?, icon = ? WHERE name = ?`,
			m.Name, m.Team, m.Icon, oldName); err != nil {
			return err
		}
		if m.Color != "" {
			if _, err := t.Exec(`UPDATE employees SET color = ? WHERE name = ?`, m.Color, m.Name); err != nil {
				return err
			}
		}
		if m.Name == oldName {
			return nil
		}
		if _, err := t.Exec(`UPDATE OR REPLACE shifts SET name = ? WHERE name = ?`, m.Name, oldName); err != nil {
			return err
		}
		return renameInBlobs(t, oldName, m.Name)
	})
}

// renameInBlobs schreibt den Namen auch in Templates und KW-Plan um; beide
// liegen als JSON-Dokumente in der Datenbank.
func renameInBlobs(t *sql.Tx, oldName, newName string) error {
	rows, err := t.Query(`SELECT name, data FROM templates`)
	if err != nil {
		return err
	}
	tmpls := map[string]domain.Template{}
	for rows.Next() {
		var name, data string
		if err := rows.Scan(&name, &data); err != nil {
			rows.Close()
			return err
		}
		tmpl := domain.Template{}
		json.Unmarshal([]byte(data), &tmpl)
		if days, ok := tmpl[oldName]; ok {
			delete(tmpl, oldName)
			tmpl[newName] = days
			tmpls[name] = tmpl
		}
	}
	if err := closeRows(rows); err != nil {
		return err
	}
	for name, tmpl := range tmpls {
		if err := insertTemplate(t, name, tmpl); err != nil {
			return err
		}
	}

	rows, err = t.Query(`SELECT kw, names FROM ruf_kw`)
	if err != nil {
		return err
	}
	plans := map[string]any{}
	for rows.Next() {
		var kw, raw string
		if err := rows.Scan(&kw, &raw); err != nil {
			rows.Close()
			return err
		}
		var v any
		if json.Unmarshal([]byte(raw), &v) != nil {
			continue
		}
		if replaced, changed := replaceName(v, oldName, newName); changed {
			plans[kw] = replaced
		}
	}
	if err := closeRows(rows); err != nil {
		return err
	}
	for kw, v := range plans {
		if err := insertRufKW(t, kw, v); err != nil {
			return err
		}
	}
	return nil
}

// replaceName tauscht oldName gegen newName in einem Wocheneintrag - der hält
// entweder einen Namen oder eine Liste.
func replaceName(v any, oldName, newName string) (any, bool) {
	switch val := v.(type) {
	case string:
		if val == oldName {
			return newName, true
		}
	case []any:
		changed := false
		for i, item := range val {
			if s, ok := item.(string); ok && s == oldName {
				val[i] = newName
				changed = true
			}
		}
		return val, changed
	}
	return v, false
}

// DeleteEmployee entfernt den Mitarbeiter und jeden Schichteintrag mit seinem
// Namen. Zurück kommen die Einträge und der Mitarbeiter selbst, damit ein
// späteres Wiederherstellen Team, Farbe und Symbol mitbringt.
func (s *Store) DeleteEmployee(ctx context.Context, name string) (domain.Employee, map[string]map[string]bool, error) {
	var gone domain.Employee
	backup := map[string]map[string]bool{}
	err := s.tx(ctx, "mitarbeiter:löschen", name, func(t *sql.Tx) error {
		var prefs string
		switch err := t.QueryRow(`SELECT name, team, color, icon, prefs FROM employees WHERE name = ?`, name).
			Scan(&gone.Name, &gone.Team, &gone.Color, &gone.Icon, &prefs); err {
		case nil:
			gone.Prefs = map[string]string{}
			json.Unmarshal([]byte(prefs), &gone.Prefs)
		case sql.ErrNoRows:
		default:
			return err
		}
		rows, err := t.Query(`SELECT date, shift FROM shifts WHERE name = ?`, name)
		if err != nil {
			return err
		}
		for rows.Next() {
			var date, shift string
			if err := rows.Scan(&date, &shift); err != nil {
				rows.Close()
				return err
			}
			if backup[date] == nil {
				backup[date] = map[string]bool{}
			}
			backup[date][shift] = true
		}
		if err := closeRows(rows); err != nil {
			return err
		}
		if _, err := t.Exec(`DELETE FROM shifts WHERE name = ?`, name); err != nil {
			return err
		}
		_, err = t.Exec(`DELETE FROM employees WHERE name = ?`, name)
		return err
	})
	return gone, backup, err
}

// AddEmployees legt mehrere Mitarbeiter in einer Transaktion an und sagt, wie
// viele neu waren; vorhandene Namen bleiben unangetastet.
func (s *Store) AddEmployees(ctx context.Context, list []domain.Employee) (added, skipped int, err error) {
	err = s.tx(ctx, "mitarbeiter:mehrere", plural(len(list), "Eintrag", "Einträge"), func(t *sql.Tx) error {
		added, skipped = 0, 0
		for _, m := range list {
			var exists int
			if err := t.QueryRow(`SELECT COUNT(*) FROM employees WHERE name = ?`, m.Name).Scan(&exists); err != nil {
				return err
			}
			if exists > 0 {
				skipped++
				continue
			}
			if err := insertEmployee(t, m); err != nil {
				return err
			}
			added++
		}
		return nil
	})
	return added, skipped, err
}

func (s *Store) SetColor(ctx context.Context, name, color string) error {
	return s.tx(ctx, "mitarbeiter:farbe", name, func(t *sql.Tx) error {
		_, err := t.Exec(`UPDATE employees SET color = ? WHERE name = ?`, color, name)
		return err
	})
}

func (s *Store) SetPrefs(ctx context.Context, name string, prefs map[string]string) error {
	return s.tx(ctx, "mitarbeiter:wünsche", name, func(t *sql.Tx) error {
		raw, err := json.Marshal(prefs)
		if err != nil {
			return err
		}
		_, err = t.Exec(`UPDATE employees SET prefs = ? WHERE name = ?`, string(raw), name)
		return err
	})
}

// ── Notes, Soll, holidays, templates, KW plan ─────────────────────────────────

func (s *Store) SetNote(ctx context.Context, date, text string) error {
	return s.tx(ctx, "notiz", date, func(t *sql.Tx) error {
		if text == "" {
			_, err := t.Exec(`DELETE FROM notes WHERE date = ?`, date)
			return err
		}
		_, err := t.Exec(`INSERT OR REPLACE INTO notes (date, text) VALUES (?, ?)`, date, text)
		return err
	})
}

func (s *Store) SetSoll(ctx context.Context, soll domain.SollBesetzung) error {
	return s.tx(ctx, "soll", "", func(t *sql.Tx) error {
		return setSetting(t, "soll", soll)
	})
}

func (s *Store) AddCustomHoliday(ctx context.Context, ch domain.CustomHoliday) error {
	return s.tx(ctx, "feiertag:neu", ch.Date+" "+ch.Name, func(t *sql.Tx) error {
		_, err := t.Exec(`INSERT OR REPLACE INTO custom_holidays (date, name, country) VALUES (?, ?, ?)`,
			ch.Date, ch.Name, ch.Country)
		return err
	})
}

// AddCustomHolidays legt mehrere Feiertage in einer Transaktion an. Ein Eintrag,
// den es mit demselben Datum und Namen schon gibt, zählt als übersprungen.
func (s *Store) AddCustomHolidays(ctx context.Context, list []domain.CustomHoliday) (added, skipped int, err error) {
	err = s.tx(ctx, "feiertag:mehrere", plural(len(list), "Eintrag", "Einträge"), func(t *sql.Tx) error {
		added, skipped = 0, 0
		for _, ch := range list {
			res, err := t.Exec(`INSERT OR IGNORE INTO custom_holidays (date, name, country) VALUES (?, ?, ?)`,
				ch.Date, ch.Name, ch.Country)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				added++
			} else {
				skipped++
			}
		}
		return nil
	})
	return added, skipped, err
}

func (s *Store) DeleteCustomHoliday(ctx context.Context, date, name string) error {
	return s.tx(ctx, "feiertag:löschen", date+" "+name, func(t *sql.Tx) error {
		_, err := t.Exec(`DELETE FROM custom_holidays WHERE date = ? AND name = ?`, date, name)
		return err
	})
}

func (s *Store) SaveTemplate(ctx context.Context, name string, tmpl domain.Template) error {
	return s.tx(ctx, "template:speichern", name, func(t *sql.Tx) error {
		return insertTemplate(t, name, tmpl)
	})
}

func (s *Store) DeleteTemplate(ctx context.Context, name string) error {
	return s.tx(ctx, "template:löschen", name, func(t *sql.Tx) error {
		_, err := t.Exec(`DELETE FROM templates WHERE name = ?`, name)
		return err
	})
}

func (s *Store) SaveRufKW(ctx context.Context, plan map[string]any) error {
	return s.tx(ctx, "kw-plan:speichern", plural(len(plan), "Woche", "Wochen"), func(t *sql.Tx) error {
		if _, err := t.Exec(`DELETE FROM ruf_kw`); err != nil {
			return err
		}
		for kw, names := range plan {
			if err := insertRufKW(t, kw, names); err != nil {
				return err
			}
		}
		return nil
	})
}

// ── History ───────────────────────────────────────────────────────────────────

func (s *Store) History(ctx context.Context, limit int) ([]domain.ChangeEntry, error) {
	out := []domain.ChangeEntry{}
	rows, err := s.db.QueryContext(ctx, `SELECT ts, action, detail FROM changelog ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var e domain.ChangeEntry
		if err := rows.Scan(&e.Time, &e.Action, &e.Detail); err != nil {
			rows.Close()
			return out, err
		}
		out = append(out, e)
	}
	return out, closeRows(rows)
}
