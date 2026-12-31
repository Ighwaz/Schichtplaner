# Schichtplaner: was der Code nicht verrät

Kurz halten: Hier steht nur, was man dem Code nicht ansieht. Signaturen und Dateilisten gehören nicht hierher, sie veralten.

Desktop-Schichtplanung, Go mit Wails, Oberfläche in einer HTML-Datei. Modulname: `schichtplaner`.

## Aufteilung
- `internal/domain`: Begriffe und Regeln. Rechnet nur, kennt weder Datenbank noch HTTP.
- `internal/store`: SQLite, Transaktionen, Änderungsverlauf.
- `internal/httpapi`: Anfragen lesen, `domain` und `store` rufen, antworten. Keine Regeln hier.
- Neue Wege kommen in den `switch` von `ServeHTTP` in `internal/httpapi/server.go`.

## Fachliches
- Schichten immer in dieser Reihenfolge: `frueh`, `normal`, `spaet`, `rufbereitschaft` (`allShifts`). Rufbereitschaft läuft neben den anderen her.
- Das Soll steht in `AppData.Soll`. Die Vorgabe ist frueh 1, **normal 0**, spaet 1, rufbereitschaft 1. Ein Soll von 0 ist gültig und heißt: hier fehlt nie jemand.
- Ein Tag ohne Eintrag fehlt in `Schichten`. `SlotFor` liefert dann einen leeren Tag.
- Tagesschlüssel sind `JJJJ-MM-TT`; `IstTagesschluessel` prüft sie. Als Text verglichen sind sie richtig geordnet.

## HTTP
- Erfolg: `writeJSON(w, wert)`. Ungültige Eingabe: `http.Error(w, text, 400)`.
- Ganzer Plan: `d, ok := srv.data(r.Context(), w)`; bei `!ok` nur `return`, gemeldet ist schon.
- Leere Listen müssen als `[]` ankommen, nie als `null`: mit `[]T{}` anlegen.

## Stil
- Kommentare, Fehlermeldungen und Testnamen auf Deutsch. Kommentare sagen, warum etwas so ist.
- Tests stehen im selben Paket, nur mit `testing`, ohne Zusatzbibliothek.

## Testhelfer in `internal/httpapi`
- `call` taugt nur für Antworten, die ein JSON-**Objekt** sind. Für JSON-**Listen** und Statuscodes `roh` nehmen.
- `newTestApp` liefert einen Server mit leerer Datenbank und Vorgabe-Soll, `addShift` legt fehlende Personen selbst an.
- Testtage dürfen kein Feiertag des Teams sein, sonst fragt die App nach, statt einzutragen. Der 3.4.2026 ist Karfreitag; unverfänglich sind der 7. bis 10.4.2026.

## Prüfen
- Go: `gofmt -l .`, `go vet ./...`, `go test ./...`
- Oberfläche: `npm ci`, dann `npm test` (Typprüfung und Tests)
- Dasselbe läuft in der CI bei jedem PR.
