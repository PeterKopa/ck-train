The Deployment's pod template should have a stable label, for example `app: web`.

The Service selector must match that label exactly.

Useful commands to check your work:
- `kubectl -n exam-basic get deploy web -o yaml`
- `kubectl -n exam-basic get svc web -o yaml`
- `kubectl -n exam-basic get pods --show-labels`
