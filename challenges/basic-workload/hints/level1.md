Arbeite zuerst mit einem Namespace und einem Deployment.

Hilfreiche Reihenfolge:
- Namespace pruefen oder anlegen
- Deployment mit 3 Replicas erzeugen
- Containername explizit auf web setzen

Wenn du schnell iterieren willst, ist `kubectl create deployment` plus `kubectl set` oder ein kurzes YAML-Manifest oft am schnellsten.
