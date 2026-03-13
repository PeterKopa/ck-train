# ck-train

`ck-train` ist ein lokaler Kubernetes Exam Trainer fuer CKA- und CKAD-nahe Aufgaben. Statt Wissensfragen bekommst du echte Cluster-Labs gegen einen Kind-Cluster. Jede Challenge hat:

- einen Startzustand
- eine Aufgabenbeschreibung
- mehrere Hinweise
- eine Referenzloesung
- eine deklarative Verifikation gegen den Clusterzustand

Der Fokus liegt auf Erweiterbarkeit: Neue Aufgaben sollen als Datenpakete hinzugefuegt werden koennen, ohne dass der Go-Code fuer jede einzelne Challenge angepasst werden muss.

## Architektur

Die Anwendung ist absichtlich Go-zentriert gehalten:

- `cmd/ck-train`: Startpunkt fuer den lokalen Webserver
- `internal/challenges`: Laden und Validieren von YAML-basierten Challenge-Paketen
- `internal/kube`: Setup-, Reset- und Verifikationslogik gegen Kubernetes
- `internal/progress`: lokale Fortschrittsspeicherung in JSON
- `challenges/`: Aufgabenkatalog mit setup, hints und solution pro Challenge

Der aktuelle MVP nutzt:

- Go fuer Backend und Webserver
- HTML-Templates plus leichtes JavaScript statt Node-Frontend
- `kubectl` fuer Setup und Reset
- `client-go` fuer die Verifikation
- Kind als Zielcluster

## Devcontainer auf macOS

Das Setup ist fuer lokale Entwicklung mit VS Code auf macOS gedacht.

Voraussetzungen:

1. Docker Desktop ist installiert und laeuft.
2. VS Code hat die Dev Containers Extension.
3. Das Repo wird in einem Devcontainer geoeffnet.

Der Devcontainer basiert auf einem eigenen Dockerfile mit dem Microsoft Go Devcontainer Image als Basis.

`kubectl` und `kind` werden direkt waehrend des Image-Builds ueber Homebrew installiert. Dadurch spart ein Rebuild Zeit, weil die Tools nicht erst in `postCreate` nachinstalliert werden muessen.

Fuer den Cluster nutzt der Devcontainer `docker-in-docker`. Das heisst:

- der Docker-Daemon laeuft im Devcontainer
- `kind` erzeugt seinen Cluster innerhalb dieses Devcontainers
- der Cluster ist vom Host isoliert
- ein Rebuild des Devcontainers setzt auch den Cluster sauber zurueck

Die Docker-Feature-Konfiguration ist bewusst schlank gehalten und nutzt Moby plus Buildx und Compose-Switch, ohne zusaetzliche Git-Features oder hostgebundene Docker-Sockets.

Das Setup bringt mit:

- Go
- Homebrew
- isolierten Docker-Daemon im Devcontainer
- `kubectl`
- `kind`
- `tilt`

Homebrew ist im Container direkt verfuegbar und kann fuer weitere CLI-Tools genutzt werden.

Nach dem Oeffnen im Container kannst du einen Cluster anlegen:

```bash
kind create cluster --name ck-train
```

Danach startest du die App mit:

```bash
go run ./cmd/ck-train
```

Fuer die taegliche Steuerung nutze primaer Tilt:

```bash
tilt up
```

Im `Tiltfile` ist der Ablauf vorkonfiguriert:

- `cluster-health` laeuft beim Start automatisch
- `ck-train-server` startet erst nach erfolgreichem Health-Check
- manuelle Helper-Resources: `cluster-info`, `kind-create`, `kind-delete`, `kubectl-get-nodes`

Das `Makefile` bleibt als optionaler CLI-Fallback erhalten:

- `make cluster-info`
- `make kind-create`
- `make kind-delete`
- `make get-nodes`
- `make cluster-health`

Die Health-Pruefung liefert eine Kurzdiagnose fuer Context, API-Erreichbarkeit und Node-Ready-Status.

Die Weboberflaeche ist dann unter `http://localhost:8080` erreichbar.

Hinweis zur Isolation:

- Der `kind`-Cluster lebt nur im Devcontainer.
- Auf deinem macOS-Host siehst du diesen Cluster nicht als normalen Host-Cluster.
- Wenn der Cluster kaputt ist, kannst du den Devcontainer neu bauen und damit sauber neu starten.

## Lokale Entwicklung ohne Devcontainer

Wenn du lieber direkt auf deinem macOS arbeitest, brauchst du lokal:

- Go 1.24+
- `kubectl`
- `kind`
- Docker Desktop

Dann gilt derselbe Ablauf:

```bash
kind create cluster --name ck-train
go run ./cmd/ck-train
```

## Challenge-Format

Jede Challenge liegt in einem eigenen Verzeichnis, zum Beispiel:

```text
challenges/basic-workload/
	challenge.yaml
	setup/
	hints/
	solution/
```

Die Datei `challenge.yaml` beschreibt Metadaten, Setup, Reset, Hinweise, Loesung und die Verifikationsregeln.

Beispielhafte Check-Typen im MVP:

- `resource_exists`
- `field_equals`
- `container_image`
- `deployment_available`
- `service_port`

Damit lassen sich viele Standardaufgaben aus CKA und CKAD schon deklarativ abbilden. Fuer komplexere Labs kann die Verifier-Engine spaeter um weitere Check-Typen erweitert werden.

## Neue Aufgaben hinzufuegen

Der gewollte Workflow ist datengetrieben:

1. Neues Verzeichnis unter `challenges/` anlegen.
2. `challenge.yaml` mit Metadaten und Checks erstellen.
3. Setup-Manifeste, Hinweise und Referenzloesung hinzufuegen.
4. App starten und die neue Challenge im UI pruefen.

Solange die Aufgabe mit vorhandenen Check-Typen beschrieben werden kann, ist keine Aenderung am Go-Code noetig.

## Aktueller Stand

Der aktuelle MVP enthaelt bereits:

- eine lauffaehige Weboberflaeche
- Fortschrittsspeicherung lokal in `.ck-train-progress.json`
- eine erste Beispiel-Challenge `basic-workload`
- Starten, Reset, Verifikation, Hinweise und Loesung

## Naechste sinnvolle Ausbaustufen

1. Mehr Check-Typen fuer RBAC, Probes, ConfigMaps, Ingress und Troubleshooting.
2. Mehrere Challenge-Sets fuer CKA und CKAD.
3. Optionaler Cluster-Adapter, damit spaeter neben Kind auch andere Cluster-Targets funktionieren.
4. Import und Export von Fortschritt und eigenem Challenge-Katalog.