Das Deployment sollte Pods mit einem stabilen Label haben, zum Beispiel `app: web`.

Der Service muss genau auf dieses Label selektieren.

Praktische Checks:
- `kubectl -n exam-basic get deploy web -o yaml`
- `kubectl -n exam-basic get svc web -o yaml`
- `kubectl -n exam-basic get pods --show-labels`
