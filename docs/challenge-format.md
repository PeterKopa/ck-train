# Challenge Format

Challenges are self-contained directory packages. The application discovers and
loads them from the `challenges/` directory at startup. No Go code changes are
needed to add new challenges — content is entirely data-driven.

Challenge packages are trusted operational input: setup and reset manifests are
applied or deleted against the configured kind cluster. Review imported setup,
reset, and solution manifests before use, and run unfamiliar content only
against a disposable kind cluster. Start, reset, and verify operations validate
and bind to the expected kind target before accessing the cluster; target
binding does not make challenge content trustworthy and does not attest
provider provenance.

---

## Directory Structure

```
challenges/
└── <challenge-id>/
    ├── challenge.yaml        # Required — challenge definition
    ├── setup/
    │   └── *.yaml            # Kubernetes manifests applied on start/reset
    ├── hints/                # Optional — for file-backed hints
    │   ├── level1.md         # Hint files (Markdown), one per level
    │   └── level2.md
    └── solution/
        └── solution.yaml     # Reference solution manifest
```

Multilingual packages can place hint Markdown inline in `hints[].textI18n`, so
the `hints/` directory is optional. File-backed hints keep the `file` reference.
All paths inside `challenge.yaml` must be relative to the challenge directory and must not escape it.

---

## `challenge.yaml` Schema

A `challenge.yaml` file contains exactly one YAML document with unique mapping
keys. Empty files, additional documents, invalid trailing content and duplicate
mapping keys produce a `parse <path>: ...` error; this applies to challenge
definitions, not to referenced Kubernetes manifests.

```yaml
apiVersion: cktrain.dev/v1alpha1   # Required exact value
kind: Challenge                   # Required exact value
metadata:
  id: <string>                    # Unique identifier, must match directory name
  titleI18n:                      # Multilingual title map
    en: <string>                  # Required in multilingual packages
    de: <string>                  # Required by LoadDir
  difficulty: <string>            # beginner | intermediate | advanced
  tags:
    - <string>                    # e.g. cka, ckad, deployment, service

spec:
  cluster: kind                   # Required exact value (currently only "kind")
  summaryI18n:                    # Multilingual summary map
    en: <string>
    de: <string>
  instructionsI18n:               # Multilingual ordered steps
    en:
      - <string>
    de:
      - <string>

  setup:
    apply:
      - <path>                    # Manifests applied when the challenge starts
  reset:
    delete:
      - <path>                    # Manifests deleted during reset
    apply:
      - <path>                    # Optional: manifests re-applied after delete

  hints:
    - titleI18n:                  # Multilingual hint title
        en: <string>
        de: <string>
      textI18n:                   # Multilingual inline hint body
        en: <string>
        de: <string>
      # file: <path>              # Optional Markdown path; validated if supplied

  solution:
    file: <path>                  # Path to the YAML reference solution
    explanationI18n:              # Optional multilingual solution explanation
      en: <string>
      de: <string>

  checks:
    - id: <string>                # Unique identifier within the challenge
      type: <string>              # See Check Types for type-specific fields
      messageI18n:                # Multilingual check message
        en: <string>
        de: <string>
      resource: <ResourceRef>     # Kubernetes object to inspect
```

Use translation maps for challenge text as shown above. A package with any
translation map uses multilingual validation. Packages without translation maps
use `metadata.title`, `spec.summary`, `spec.instructions`, `hints[].title`,
`hints[].file` and `checks[].message`, as shown in the
[single-language example](#single-language-example) under
[Localized challenge text](#localized-challenge-text).

`apiVersion` must be exactly `cktrain.dev/v1alpha1`, `kind` must be exactly
`Challenge`, and `spec.cluster` must be exactly `kind`. Missing or unsupported
values fail challenge loading with a field-specific error (and the server does
not start with an invalid registry). There is no implicit migration for local
challenge files missing these identity fields; update them to the exact
supported values.

---

## Localized challenge text

`I18n` fields attach translations to the same challenge, hint, check or
solution. Use locale codes such as `de` and `en` as keys. Each value is a
string except in `instructionsI18n`, where each language has its own ordered
list of steps.
See [ADR 0003](adr/0003-localized-challenge-text.md) and
[ADR 0004](adr/0004-canonical-localized-challenge-text.md) for the design.

In a multilingual package every text field is provided in the locale maps, so
the single-language fields can be omitted. This excerpt shows the map-only form
with inline hints:

```yaml
metadata:
  titleI18n: {de: Portal reparieren, en: Repair the portal}
spec:
  summaryI18n:
    de: Stelle das Portal wieder her.
    en: Restore the portal.
  instructionsI18n:
    de: [Prüfe das Deployment portal.]
    en: [Inspect the portal Deployment.]
  hints:
    - titleI18n: {de: Anzahl der Replikate, en: Replica count}
      textI18n:
        de: Vergleiche die gewünschte und die verfügbare Anzahl.
        en: Compare desired and available replicas.
  solution:
    file: solution/solution.yaml
    explanationI18n:
      de: Zwei Replikate stellen den Betrieb wieder her.
      en: Two replicas restore service.
  checks:
    - id: deployment-replicas
      type: field_equals
      messageI18n: {de: Zwei Replikate angefordert., en: Two replicas requested.}
      resource: {apiVersion: apps/v1, kind: Deployment, namespace: exam-repair, name: portal}
      field: spec.replicas
      value: 2
```

Keep IDs, file paths, setup, reset, resource references and expected values
shared. A hint's `textI18n` holds inline Markdown, so `file` is optional for a
multilingual hint; a supplied `file` keeps path validation. A solution's
`explanationI18n` describes the solution while the manifest stays in `file`.

### Single-language example

A package with no translation map keeps its single-language fields and continues
to load unchanged:

```yaml
metadata:
  title: Portal reparieren
spec:
  summary: Stelle das Portal wieder her.
  instructions:
    - Prüfe das Deployment portal.
  hints:
    - title: Anzahl der Replikate
      file: hints/level1.md
  solution:
    file: solution/solution.yaml
  checks:
    - id: deployment-replicas
      type: field_equals
      message: Zwei Replikate angefordert.
      resource: {apiVersion: apps/v1, kind: Deployment, namespace: exam-repair, name: portal}
      field: spec.replicas
      value: 2
```

### Translation validation

A package with any translation map, even an empty map on a single hint or
check, uses multilingual validation. By default, `LoadDir` requires both
English (`en`) and German (`de`) throughout that package, and `en` is
mandatory: `LoadDirWithLocales` rejects a required locale set without `en`.

- Provide a translated title, summary and at least one instruction per
  required language. The lists may have different lengths.
- Translate each hint title and body and each check message.
- The solution explanation is optional. When included, translate it into
  every required language.
- Supply non-blank text for each required value, including each step.
  Every required locale must be present in the maps even when a legacy field
  is also present; a missing or blank entry fails loading. Errors identify the
  file, field and language, for example `spec.instructionsI18n.de[1]` for the
  second German step or `spec.checks[0].messageI18n.en` for a missing English
  check message.

When a legacy field and its translation map are both present, the map wins.
After validation, the loader derives the in-memory legacy values from the `en`
entry: `metadata.title`, `spec.summary`, `spec.instructions` (a copy of the
English list), each hint `title`, each hint body from `textI18n.en` and each
check `message`. `Challenge.HintContent` returns the derived body for
multilingual hints and reads the referenced file for single-language hints.

Additional languages are allowed. Go callers can pass a different required
set to `LoadDirWithLocales`. That set must always include `en`.

A package without translation maps keeps its original wording. The loader
copies the original title, summary, steps, hint titles and bodies, and check
messages into the in-memory `en` entries. This compatibility key does not
indicate the source language. Loading leaves files on disk unchanged.
For single-language packages, the loader reads the hint file at load time and
the UI serves the resulting `en` map entry.

The shipped challenges include German and English text in the maps, with
inline hints and no hint Markdown files. The UI selects each display field from
its translation map: the negotiated locale first, then `en`. See
[language selection](api.md#language-selection).
The E2E fixture rewrites namespace references in translations just as it
does in the original instructions.

---

## Check Types

Each check in `spec.checks` has a common set of base fields plus type-specific
fields.

### Common Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | string | yes | Unique identifier within the challenge |
| `type` | string | yes | Check type (see below) |
| `messageI18n` | map[string]string | multilingual packages | Display descriptions keyed by locale, with an entry for each required locale |
| `message` | string | single-language packages | Source description copied into the in-memory `messageI18n.en` entry at load time |
| `resource` | ResourceRef | yes | The Kubernetes object to inspect; for `rbac_can_i`, the target of the authorization question (name optional) |

Check IDs must be unique within `spec.checks`. The examples below use
`messageI18n`. For a package without translation maps, use `message` as shown in
the [single-language example](#single-language-example).

### `ResourceRef`

```yaml
resource:
  apiVersion: apps/v1       # API group and version
  kind: Deployment
  namespace: my-namespace   # Omit for cluster-scoped resources
  name: my-deployment
```

`name` is optional only for `rbac_can_i`, where an omitted name asks about the
verb on every object of the kind; there, `namespace` is the target namespace of
the authorization question.

---

### `resource_exists`

Passes if the referenced resource can be fetched without a 404.

```yaml
- id: namespace-exists
  type: resource_exists
  messageI18n: {de: Namespace exam-basic existiert., en: Namespace exam-basic exists.}
  resource:
    apiVersion: v1
    kind: Namespace
    name: exam-basic
```

---

### `field_equals`

Passes if a dot-separated field path inside the resource matches an expected
value. Nested fields are supported (e.g. `spec.template.metadata.labels.app`).

```yaml
- id: deployment-replicas
  type: field_equals
  messageI18n: {de: Das Deployment hat genau 3 Replikate., en: Deployment has exactly 3 replicas.}
  resource:
    apiVersion: apps/v1
    kind: Deployment
    namespace: exam-basic
    name: web
  field: spec.replicas
  value: 3
```

| Extra field | Type | Description |
|-------------|------|-------------|
| `field` | string | Dot-separated path into the resource object |
| `value` | any | Expected value (string, int, bool) |

---

### `container_image`

Passes if a named container inside a pod template uses the specified image.

```yaml
- id: container-image
  type: container_image
  messageI18n: {de: Container web verwendet nginx:1.27., en: Container web uses nginx:1.27.}
  resource:
    apiVersion: apps/v1
    kind: Deployment
    namespace: exam-basic
    name: web
  container: web
  value: nginx:1.27
```

| Extra field | Type | Description |
|-------------|------|-------------|
| `container` | string | Name of the container inside the pod template |
| `value` | string | Expected image string (e.g. `nginx:1.27`) |

---

### `deployment_available`

Passes if `status.availableReplicas` is greater than or equal to `minAvailable`.

```yaml
- id: deployment-available
  type: deployment_available
  messageI18n: {de: Alle 3 Replikate sind verfügbar., en: All 3 replicas are available.}
  resource:
    apiVersion: apps/v1
    kind: Deployment
    namespace: exam-basic
    name: web
  minAvailable: 3
```

| Extra field | Type | Description |
|-------------|------|-------------|
| `minAvailable` | int | Minimum number of available replicas |

---

### `pod_ready`

Passes if a core `v1` Pod has a `Ready` condition whose status is `True`.
This is a point-in-time, declarative check for one Pod selected by name in an
explicit namespace. Matching is literal: `status.conditions` must contain an
entry with type `Ready` and the string `True` as its status. Unrelated
conditions are ignored, and neither a `Running` phase nor a `ContainersReady`
condition satisfies the check. Challenge authors must supply
`resource.namespace`; the namespace requirement is enforced at verification
time rather than at load time.

A resource other than `v1/Pod` fails verification with a configuration error
before the object is fetched, and an omitted namespace fails with
`resource Pod/<name> requires a namespace`. Other Kubernetes API errors
propagate as verification errors. Failure details cover the missing and
not-ready cases: a missing Pod fails with `Pod/<name> fehlt`; missing, empty or
non-list conditions fail with
`Pod/<name>: keine Statusbedingungen vorhanden`; a missing `Ready` condition
fails with `Pod/<name>: Bedingung Ready nicht gefunden`; an invalid `Ready`
status fails with `Pod/<name>: Ready-Status fehlt oder ist ungültig`; and a
`Ready` status other than `True` fails with
`Pod/<name>: Ready erwartet True, gefunden <status>`.

The check has no type-specific fields beyond the common `resource`.

```yaml
- id: pod-ready
  type: pod_ready
  messageI18n: {de: Pod web ist bereit., en: Pod web is ready.}
  resource:
    apiVersion: v1
    kind: Pod
    namespace: exam-basic
    name: web
```

---

### `service_port`

Passes if the Service definition exposes a specific port, optionally also
checking the target port.

```yaml
- id: service-port
  type: service_port
  messageI18n: {de: Service web stellt Port 80 bereit., en: Service web exposes port 80.}
  resource:
    apiVersion: v1
    kind: Service
    namespace: exam-basic
    name: web
  port: 80
  targetPort: 80        # optional
```

| Extra field | Type | Description |
|-------------|------|-------------|
| `port` | int32 | Service port number |
| `targetPort` | int32 | Target container port (optional) |

---

### `service_selector_matches`

Passes if a core `v1` Service's `spec.selector` contains every expected label
key/value pair. The resource must be `v1/Service` with a `namespace` and `name`.
An omitted or empty `labels` map or a non-`v1/Service` resource fails loading;
the namespace requirement is enforced at verification time, and the verifier
re-checks the `labels`, `v1/Service` and `name` constraints before fetching the
object.

Matching is a subset match: every expected `labels` pair must be present in
`spec.selector` with an exact string value, and extra selector keys are allowed.
Selector keys are looked up literally, so qualified keys containing dots or `/`
match as plain keys rather than dot-separated paths. Expected keys are sorted
lexicographically and verification stops at the first failing key. Failure
details deterministically name that key as
`spec.selector["<key>"]: erwartet "<want>", ...` and distinguish a different
string value (`gefunden "<got>"`), an absent key (`Schlüssel fehlt`), a missing,
`null` or empty selector (`spec.selector fehlt`), a selector that is not a map
(`spec.selector ist ungültig`) and a non-string selector value
(`gefunden <v> (kein String)`). A missing Service fails with
`Service/<name> fehlt`; other Kubernetes API errors propagate as verification
errors. The `field` and `value` fields are not used by this check.

```yaml
- id: service-selector
  type: service_selector_matches
  messageI18n: {de: Service selektiert app=web., en: The Service selects Pods with the app=web label.}
  resource:
    apiVersion: v1
    kind: Service
    namespace: exam-basic
    name: web
  labels: {app: web}
```

| Extra field | Type | Description |
|-------------|------|-------------|
| `labels` | map[string]string | Required and non-empty; every expected key/value pair must be present in the Service's `spec.selector` |

---

### `configmap_key_exists`

Passes if a ConfigMap has a key with the given name. The resource must be the
namespaced core `v1` ConfigMap; an omitted or blank `key` fails loading. Other
kinds or API versions fail verification with a configuration error before the
object is fetched. The key is looked up literally in `data` and `binaryData`;
presence is name-only, so an empty value still counts and values are never
decoded or compared. A missing ConfigMap fails with `ConfigMap/<name> fehlt`,
and a missing key fails with
`Schlüssel "<key>" in ConfigMap/<name> nicht gefunden`.

```yaml
- id: configmap-key
  type: configmap_key_exists
  messageI18n: {de: ConfigMap web enthält den Schlüssel app.conf., en: ConfigMap web contains key app.conf.}
  resource:
    apiVersion: v1
    kind: ConfigMap
    namespace: exam-basic
    name: web
  key: app.conf
```

| Extra field | Type | Description |
|-------------|------|-------------|
| `key` | string | Required literal key name; dots are part of the name |

---

### `secret_key_exists`

Passes if a Secret has a key with the given name. The resource must be the
namespaced core `v1` Secret; an omitted or blank `key` fails loading. Other
kinds or API versions fail verification with a configuration error before the
object is fetched. The key is looked up literally in `data` only; Kubernetes
merges `stringData` into `data` when the object is written. Presence is
name-only, so an empty value still counts and values are never decoded or
compared. A missing Secret fails with `Secret/<name> fehlt`, and a missing key
fails with `Schlüssel "<key>" in Secret/<name> nicht gefunden`.

```yaml
- id: secret-key
  type: secret_key_exists
  messageI18n: {de: Secret credentials enthält den Schlüssel password., en: Secret credentials contains key password.}
  resource:
    apiVersion: v1
    kind: Secret
    namespace: exam-basic
    name: credentials
  key: password
```

| Extra field | Type | Description |
|-------------|------|-------------|
| `key` | string | Required literal key name; dots are part of the name |

---

### `rbac_can_i`

Passes when a Kubernetes `SubjectAccessReview` answers `allowed: true` for the
configured subject, verb and target resource. The API server evaluates the
request with its configured authorizers, including the applicable RBAC rules, so
the check reads no Role or binding objects and performs no action on the target
object.

```yaml
- id: runner-can-list-pods
  type: rbac_can_i
  messageI18n:
    de: Der ServiceAccount ci-runner darf Pods in exam-rbac auflisten.
    en: The ci-runner ServiceAccount can list Pods in exam-rbac.
  verb: list
  subject:
    kind: ServiceAccount
    name: ci-runner
    namespace: runners
  resource:
    apiVersion: v1
    kind: Pod
    namespace: exam-rbac
```

The shipped `challenges/rbac-service-account` package is a working example of
positive `rbac_can_i` checks with a `ServiceAccount` subject and an unnamed
`apps/v1` `Deployment` target: a pass confirms that the required access exists,
without claiming that no additional access is granted.

| Extra field | Type | Description |
|-------------|------|-------------|
| `verb` | string | Required literal verb such as `list`, `get` or `create` |
| `subject.kind` | string | Required subject kind: exactly `ServiceAccount`, `User` or `Group` |
| `subject.name` | string | Required subject name |
| `subject.namespace` | string | Required for `ServiceAccount`; must be empty for `User` and `Group` |

The verifier maps each subject kind to the review identity as follows:

| Subject kind | `spec.user` | `spec.groups` |
|--------------|-------------|---------------|
| `ServiceAccount` | `system:serviceaccount:<namespace>:<name>` | `system:serviceaccounts`, `system:serviceaccounts:<namespace>`, `system:authenticated` |
| `User` | `<name>` | `system:authenticated` (`system:unauthenticated` for `system:anonymous`) |
| `Group` | omitted | `[<name>]` only |

A `User` check models no additional groups from an identity provider, and a
`Group` check evaluates that group alone.

```yaml
- id: alice-can-get-deployment
  type: rbac_can_i
  messageI18n: {de: Der User alice darf das Deployment web lesen., en: The user alice can get the Deployment web.}
  verb: get
  subject: {kind: User, name: alice}
  resource: {apiVersion: apps/v1, kind: Deployment, namespace: exam-rbac, name: web}
```

```yaml
- id: readers-can-get-namespace
  type: rbac_can_i
  messageI18n: {de: Die Gruppe exam-readers darf den Namespace exam-rbac abrufen., en: The exam-readers group can get the Namespace exam-rbac.}
  verb: get
  subject: {kind: Group, name: exam-readers}
  resource: {apiVersion: v1, kind: Namespace, name: exam-rbac}
```

Target rules follow the resolved resource scope: a namespaced kind requires
`resource.namespace`, and a cluster-scoped kind requires it to be empty. The
target namespace is independent of the subject namespace, so a ServiceAccount
can be asked about resources in another namespace. Discovery resolves
`resource.apiVersion` and `resource.kind` to the API group and plural resource.
A `resource.name` restricts the question to one object; an omitted name asks
about the verb on every object of the kind. Violating a scope rule fails
verification before a review is created.

At load time the loader validates the check fields (non-blank `verb`, a
`subject` with a supported kind, name and the namespace rules for the kind, and
a non-blank `resource.apiVersion` and `resource.kind`); an invalid check fails
loading with a `check <id>: ...` message and empty or whitespace-only required
values are rejected. At verification time the evaluator additionally parses
`resource.apiVersion`, resolves the kind through discovery and enforces the
target namespace rules; a failure there is reported as a verification error for
that check.

An allowed review passes with no detail, even when the response also carries an
evaluation error. A denied review fails with
`ServiceAccount <namespace>/<name> darf <verb> nicht auf <target>`, or
`User <name> darf ...` / `Gruppe <name> darf ...`. `<target>` names the plural
resource, appends `.<group>` for a non-core group, `/<name>` when a target name
is set and ` in Namespace <namespace>` for a namespaced kind. A server-supplied
reason is appended as ` (<reason>)` and an evaluation error as
` (Auswertungsfehler: <error>)`.

The verifier needs permission to create `SubjectAccessReview` objects (`create`
on `subjectaccessreviews` in `authorization.k8s.io/v1`). A missing permission
or any other API failure is reported as a verification error, not as a denied
learner result. A response without a boolean `status.allowed` is also a
verification error.

---

## Complete Example

See [challenges/basic-workload/challenge.yaml](../challenges/basic-workload/challenge.yaml)
for a worked real-world example that uses some of the available check types.
See [Check Types](#check-types) for the authoritative list of supported check
types.

### Basic Workload Training Fixture

The shipped `basic-workload` reference solution uses the `nginx:1.27` image,
container port 80, and three replicas. Its Deployment container intentionally
omits `runAsNonRoot: true` and `allowPrivilegeEscalation: false`; these are
accepted training-fixture risks rather than defects to auto-fix. The stock
image is not expected to start with `runAsNonRoot: true` alone, and adding
`allowPrivilegeEscalation: false` plus capability drops is optional
defense-in-depth that requires compatibility testing. Run this fixture against
the validated, disposable kind target described above; target binding applies
to the shipped challenge fixtures as well.

---

## Authoring Guidelines

- **ID** must be lowercase, hyphen-separated and match the directory name exactly.
- **Hints** are revealed incrementally in the UI. Order them from least to most
  specific. The number of hint levels is not fixed. Multilingual packages list
  inline `textI18n` hints in order; single-language packages reference
  file-backed `hints/levelN.md` files in order.
- **Reset** should fully undo all changes a user might have made. Include both
  the solution manifest and the setup manifests in `reset.delete` so the
  namespace (and everything in it) is cleanly removed before the setup is
  re-applied.
- **Checks** should be ordered roughly from coarse-grained (resource exists) to
  fine-grained (field values, availability). This makes progressive failure
  output easier to read.
