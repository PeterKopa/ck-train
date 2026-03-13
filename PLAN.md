# ck-train Plan

Dieses Dokument speichert den aktuellen Projektplan und dient als Handover fuer die weitere Arbeit in VS Code.

## Ziel

`ck-train` soll ein lokaler Kubernetes Exam Trainer fuer CKA und CKAD werden.

Der Nutzer arbeitet gegen einen echten Cluster, zum Beispiel Kind.
Die Anwendung stellt Aufgaben bereit, bereitet einen Startzustand vor, verifiziert den Zielzustand im Cluster, zeigt Hinweise in Stufen an und kann eine Referenzloesung anzeigen.

## Produktidee

- echte Cluster-Aufgaben statt Wissensquiz
- Fokus auf lokale Nutzung
- Kind als erstes Zielcluster
- neue Aufgaben sollen hauptsaechlich als Daten hinzugefuegt werden koennen
- Go als Kernsprache fuer Backend, Verifikation und Kubernetes-Integration

## Aktueller Stand

Der aktuelle MVP-Grundrahmen ist vorhanden:

- Go-Webserver unter `cmd/ck-train`
- Challenge-Loader fuer YAML-basierte Aufgaben
- Setup- und Reset-Logik ueber `kubectl`
- Verifier ueber `client-go` und Dynamic Client
- lokale Fortschrittsspeicherung in JSON
- einfache Weboberflaeche mit HTML-Templates
- Devcontainer fuer lokale Entwicklung auf macOS mit Docker Desktop
- erste Beispielaufgabe `basic-workload`

## Aktuelle Architektur

### Hauptmodule

- `cmd/ck-train/main.go`
  - Startet den lokalen HTTP-Server.

- `internal/app/server.go`
  - Rendert die UI.
  - Stellt Endpunkte fuer Start, Reset, Verifikation, Hinweise und Loesung bereit.

- `internal/challenges/types.go`
  - Definiert das Challenge-Schema.

- `internal/challenges/loader.go`
  - Laedt Challenges aus dem Dateisystem und validiert sie.

- `internal/kube/runner.go`
  - Fuehrt Setup und Reset ueber `kubectl apply/delete` aus.

- `internal/kube/verifier.go`
  - Prueft den Clusterzustand mit deklarativen Checks.

- `internal/progress/store.go`
  - Speichert Lernfortschritt lokal in `.ck-train-progress.json`.

- `challenges/`
  - Enthaelt den aufgabenspezifischen Katalog.

## Challenge-Prinzip

Jede Aufgabe liegt in einem eigenen Verzeichnis und besteht aus:

- `challenge.yaml`
- `setup/`
- `hints/`
- `solution/`

Eine Challenge beschreibt:

- Metadaten wie ID, Titel, Schwierigkeit und Tags
- Aufgabenbeschreibung
- Setup-Dateien
- Reset-Dateien
- Hinweise in mehreren Stufen
- Referenzloesung
- Verifikationsregeln

## Bereits vorhandene Check-Typen

- `resource_exists`
- `field_equals`
- `container_image`
- `deployment_available`
- `service_port`

## Naechste Schritte

### Phase 1: Verifier ausbauen

Weitere Check-Typen hinzufuegen:

- Pod Ready
- ConfigMap Key vorhanden
- Secret Key vorhanden
- Service Selector validieren
- Ingress Backend pruefen
- Probe-Konfiguration pruefen
- RBAC `can-i` Regeln pruefen
- Namespace scoped command checks nur falls noetig

Ziel:
Mehr echte CKA- und CKAD-Aufgaben ohne Sondercode pro Challenge.

### Phase 2: Challenge-Katalog erweitern

Naechste sinnvolle Aufgaben:

1. Deployment reparieren
2. ConfigMap in Pod einhaengen
3. Secret als Env Var verwenden
4. Readiness und Liveness Probe setzen
5. Service und Selector Fehler beheben
6. RBAC fuer ServiceAccount definieren
7. Ingress korrekt auf Service routen
8. Troubleshooting-Aufgabe mit defektem Image oder falschem Port

### Phase 3: UX verbessern

- Challenge-Liste nach Tags und Schwierigkeit filtern
- Status und letzte Pruefergebnisse besser visualisieren
- Start- und Reset-Meldungen klarer machen
- Hinweise erst stufenweise freigeben
- Loesung optional mit Schritt-fuer-Schritt-Erklaerung und Referenzmanifest

### Phase 4: Cluster-Management optional ausbauen

Optional spaeter:

- Kind-Cluster aus der App heraus anlegen
- Cluster-Health im UI anzeigen
- Kubeconfig-Kontext pruefen
- Warnung bei falschem Cluster-Kontext

## Bekannte Grenzen im aktuellen Stand

- nur eine Beispielaufgabe
- noch kein automatisches Cluster-Management
- noch kein echter Import oder Export von Challenge-Paketen
- aktueller Verifier deckt nur Basisfaelle ab
- Build wurde editorseitig validiert, aber in dieser Session nicht per Terminal fertig ausgefuehrt, weil das Terminal-Tool zeitweise einen Workspace-Resolver-Fehler geliefert hat

## Entwicklung lokal auf macOS

Empfohlener Weg:

1. Docker Desktop starten
2. Repo in VS Code im Devcontainer oeffnen
3. `kind create cluster --name ck-train`
4. `go run ./cmd/ck-train`
5. Anwendung unter `http://localhost:8080` testen

## Handover fuer die naechste Session

Wenn du die Arbeit spaeter fortsetzen willst, ist der sinnvollste Einstieg:

1. `go mod tidy`
2. `go build ./...`
3. `go run ./cmd/ck-train`
4. Beispiel-Challenge gegen einen laufenden Kind-Cluster pruefen
5. Danach den Verifier um neue Check-Typen erweitern

## Wichtig zur Session-Uebernahme in VS Code

Die exakte Chat-Session selbst laesst sich nicht verlaesslich in eine neue VS Code-Session "uebernehmen" wie ein Prozesszustand.
Der pragmatische Weg ist:

- Plan und Kontext im Repo speichern
- README und PLAN aktuell halten
- bei der naechsten Session den Copilot auf `PLAN.md` und `README.md` verweisen

Empfohlener Prompt fuer spaeter:

"Lies `PLAN.md` und `README.md` und arbeite Phase 1 weiter aus. Starte mit neuen Check-Typen fuer Pod Ready, ConfigMap und RBAC."