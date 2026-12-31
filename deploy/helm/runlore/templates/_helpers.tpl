{{- define "runlore.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "runlore.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "runlore.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "runlore.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "runlore.selectorLabels" -}}
app.kubernetes.io/name: {{ include "runlore.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "runlore.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "runlore.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
The pod template (metadata + spec), shared verbatim between deployment.yaml and
statefulset.yaml so the two workload kinds never drift. Takes the root context (`.`)
directly. When workloadKind is StatefulSet with persistence enabled, the "catalog"
volume is provided by volumeClaimTemplates instead of a `persistentVolumeClaim` volume
entry here — the mount by name is identical either way.
*/}}
{{- define "runlore.podTemplate" -}}
{{- $usesVolumeClaimTemplates := and (eq .Values.workloadKind "StatefulSet") .Values.persistence.enabled -}}
{{- /*
  The knowledge commons gets its own writable checkout. The mount path is READ FROM
  config.catalog.commons.dir rather than duplicated as a chart value: a second knob
  would be free to drift from the one the agent actually reads, and the failure mode
  of that drift is silent — an empty commons root indexes as zero entries and looks
  exactly like "no commons configured".

  url is what enables the feature (matching armCommons, which no-ops without it), so
  a dir set without a url renders nothing here and the agent's own validation is what
  reports it. A url WITHOUT a dir cannot be defaulted safely — it would have to guess
  a path, and guessing catalog.mountPath would let an upstream sync overwrite the
  operator's own catalog — so fail rendering with the fix named.

  The two roots are checked for CONTAINMENT, not just equality: the loader walks
  recursively, so a commons root nested under the catalog is indexed twice — once
  as shared, once as the operator's own, unmarked and competing in the tie-break.
  The agent validates this too; failing at render keeps a bad values file from
  ever reaching a cluster.
*/ -}}
{{- $commons := (.Values.config.catalog | default dict).commons | default dict -}}
{{- $commonsDir := "" -}}
{{- if $commons.url -}}
{{-   $commonsDir = $commons.dir | default "" -}}
{{-   if not $commonsDir -}}
{{-     fail "config.catalog.commons.url is set but config.catalog.commons.dir is empty — set it to a path OUTSIDE config.catalog.dir (e.g. /var/lib/runlore/commons); the two roots must not share a directory" -}}
{{-   end -}}
{{-   $catalogDir := clean (.Values.config.catalog.dir | default "") -}}
{{-   $commonsClean := clean $commonsDir -}}
{{-   if eq $commonsClean $catalogDir -}}
{{-     fail "config.catalog.commons.dir must differ from config.catalog.dir — sharing one root lets an upstream commons sync overwrite the catalog you curate into" -}}
{{-   end -}}
{{-   if or (hasPrefix (printf "%s/" $catalogDir) $commonsClean) (hasPrefix (printf "%s/" $commonsClean) $catalogDir) -}}
{{-     fail (printf "config.catalog.commons.dir (%s) and config.catalog.dir (%s) must not contain one another — the loader walks recursively, so a nested root is indexed twice" $commonsClean $catalogDir) -}}
{{-   end -}}
{{- end -}}
metadata:
  annotations:
    checksum/config: {{ include (print .Template.BasePath "/configmap.yaml") . | sha256sum }}
    {{- with .Values.podAnnotations }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  labels:
    {{- include "runlore.selectorLabels" . | nindent 4 }}
spec:
  # Give the leader time to gracefully drain its in-flight investigation on
  # SIGTERM (record the outcome + deliver) before SIGKILL — must exceed the
  # agent's internal drain grace (25s). Raise both for longer investigations.
  terminationGracePeriodSeconds: 40
  serviceAccountName: {{ include "runlore.serviceAccountName" . }}
  {{- with .Values.imagePullSecrets }}
  imagePullSecrets:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  securityContext:
    {{- toYaml .Values.podSecurityContext | nindent 4 }}
  containers:
    - name: runlore
      image: "{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}"
      imagePullPolicy: {{ .Values.image.pullPolicy }}
      args:
        - serve
        - --config
        - /etc/runlore/runlore.yaml
        - --addr
        - ":{{ .Values.service.port }}"
      ports:
        - name: http
          containerPort: {{ .Values.service.port }}
      {{- with .Values.envFrom }}
      envFrom:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      env:
        - name: POD_NAME
          valueFrom:
            fieldRef:
              fieldPath: metadata.name
        - name: POD_NAMESPACE
          valueFrom:
            fieldRef:
              fieldPath: metadata.namespace
        # The GCP cloud provider renders its Workload Identity binding command (the
        # `gcloud … add-iam-policy-binding … --member=principal://…` fix for a denied
        # preflight read) from its own principal: namespace + ServiceAccount name.
        # Namespace already comes from POD_NAMESPACE above; spec.serviceAccountName is
        # a downward-API field, so this needs no extra RBAC. Without it, the printed
        # command falls back to a <serviceaccount> placeholder the operator has to fill
        # in by hand — exactly where a wrong name gets pasted into a live IAM binding.
        - name: POD_SERVICE_ACCOUNT
          valueFrom:
            fieldRef:
              fieldPath: spec.serviceAccountName
        # Routable leader identity (#264): the agent encodes this IP into the
        # leader-election Lease identity (<podName>_<podIP>) so a NON-leader
        # replica can proxy incoming work (webhooks, Slack interactions, action
        # control) straight to the leader. Without it the identity degrades to
        # name-only and followers answer 503 instead of forwarding.
        - name: POD_IP
          valueFrom:
            fieldRef:
              fieldPath: status.podIP
        {{- with .Values.env }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
      {{- /* nil-safe: tolerate a values override that nulls `probes` or a sub-map */}}
      {{- $probes := .Values.probes | default dict }}
      {{- $startup := $probes.startup | default dict }}
      {{- $liveness := $probes.liveness | default dict }}
      {{- $readiness := $probes.readiness | default dict }}
      {{- if $startup.enabled }}
      # startupProbe owns the cold-start window (catalog clone + index warm-up).
      # It targets /healthz (process-alive), NOT /readyz: a slow first catalog
      # sync must delay readiness, never get the pod killed. While it runs,
      # liveness + readiness are suppressed, so warm-up emits no premature
      # Unhealthy events.
      startupProbe:
        httpGet:
          path: /healthz
          port: http
        periodSeconds: {{ $startup.periodSeconds | default 2 }}
        failureThreshold: {{ $startup.failureThreshold | default 30 }}
        timeoutSeconds: {{ $startup.timeoutSeconds | default 2 }}
      {{- end }}
      livenessProbe:
        # Liveness is NOT loosened — a genuine process hang still trips it.
        httpGet:
          path: /healthz
          port: http
        periodSeconds: {{ $liveness.periodSeconds | default 10 }}
        failureThreshold: {{ $liveness.failureThreshold | default 3 }}
        timeoutSeconds: {{ $liveness.timeoutSeconds | default 2 }}
      readinessProbe:
        # /readyz is gated by catalog warmth only — NOT leadership (#264), so
        # every warm replica is Ready and `helm upgrade --wait` / Flux kstatus
        # succeeds with replicaCount>1. A non-leader replica that receives a
        # webhook proxies it to the leader. The startupProbe covers the cold
        # window, so no initialDelaySeconds here.
        httpGet:
          path: /readyz
          port: http
        periodSeconds: {{ $readiness.periodSeconds | default 5 }}
        failureThreshold: {{ $readiness.failureThreshold | default 3 }}
        timeoutSeconds: {{ $readiness.timeoutSeconds | default 2 }}
      resources:
        {{- toYaml .Values.resources | nindent 8 }}
      securityContext:
        {{- toYaml .Values.securityContext | nindent 8 }}
      volumeMounts:
        - name: config
          mountPath: /etc/runlore
          readOnly: true
        - name: tmp
          mountPath: /tmp
        {{- if .Values.catalog.configMap }}
        - name: catalog
          mountPath: {{ .Values.catalog.mountPath }}
          readOnly: true
        {{- else if or .Values.catalog.gitSync .Values.persistence.enabled }}
        - name: catalog
          mountPath: {{ .Values.catalog.mountPath }}
        {{- end }}
        {{- if $commonsDir }}
        - name: commons
          mountPath: {{ $commonsDir }}
        {{- end }}
        {{- with .Values.extraVolumeMounts }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
  volumes:
    - name: config
      configMap:
        name: {{ include "runlore.fullname" . }}-config
    - name: tmp
      emptyDir: {}
    {{- if .Values.catalog.configMap }}
    - name: catalog
      configMap:
        name: {{ .Values.catalog.configMap }}
    {{- else if $usesVolumeClaimTemplates }}
    {{- /* volumeClaimTemplates (statefulset.yaml) provides the "catalog" volume — no entry here. */}}
    {{- else if or .Values.catalog.gitSync .Values.persistence.enabled }}
    - name: catalog
      {{- if .Values.persistence.enabled }}
      persistentVolumeClaim:
        claimName: {{ .Values.persistence.existingClaim | default (printf "%s-data" (include "runlore.fullname" .)) }}
      {{- else }}
      emptyDir: {}
      {{- end }}
    {{- end }}
    {{- if $commonsDir }}
    # Deliberately an emptyDir, never a PVC: the commons is a read-only mirror of an
    # upstream repo, re-cloned on startup and re-synced on its own (much longer)
    # interval. Nothing here is authored locally, so there is nothing to lose on
    # restart — and keeping it off the persisted data path means an upstream sync can
    # never dirty the volume the outcome ledger and audit log live on.
    - name: commons
      emptyDir: {}
    {{- end }}
    {{- with .Values.extraVolumes }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  {{- with .Values.nodeSelector }}
  nodeSelector:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with .Values.affinity }}
  affinity:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with .Values.tolerations }}
  tolerations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end -}}

{{/*
The TCP port an address names. Input: {value, kind: url|grpc|git|repo}. Output: the
port, "" when the address needs none, or "?" when it cannot be read. Parsed by hand
because urlParse fails the whole render on a bad URL.
*/}}
{{- define "runlore.addressPort" -}}
{{- $a := .value | toString | trim -}}
{{- if eq .kind "grpc" -}}
{{-   $a = regexReplaceAll "^(dns|passthrough):(//[^/]*/)?" $a "" -}}
{{- end -}}
{{- $hostPort := "^(\\[[0-9A-Za-z:.%_-]+\\]|[^\\[\\]:/@\\s]+)(:[0-9]+)?$" -}}
{{- $out := "?" -}}
{{- $port := "" -}}
{{- $default := "" -}}
{{- if and (eq .kind "repo") (not (contains "://" $a)) -}}
{{-   if hasPrefix "/" $a -}}
{{-     $out = "" -}}
{{-   else -}}
{{-     $port = regexFind ":[0-9]+$" (regexFind "^[^/]*" $a) -}}
{{-     $default = "443" -}}
{{-   end -}}
{{- else if regexMatch "^[A-Za-z][A-Za-z0-9+.-]*://" $a -}}
{{-   $scheme := lower (regexFind "^[^:]+" $a) -}}
{{-   $rest := regexReplaceAll "^[^:]+://" $a "" -}}
{{-   $authority := regexFind "^[^/?#]*" $rest -}}
{{-   $hp := regexReplaceAll "^.*@" $authority "" -}}
{{- /* "user:12/34@host": a "/" in a password, so what looks like a port is part of it. */}}
{{-   $split := and (not (contains "@" $authority)) (contains ":" $authority) (contains "@" (trimPrefix $authority $rest)) -}}
{{-   if eq $scheme "file" -}}
{{-     $out = "" -}}
{{-   else if and (regexMatch $hostPort $hp) (not $split) -}}
{{-     $port = regexFind ":[0-9]+$" $hp -}}
{{-     $default = get (dict "http" "80" "https" "443" "ssh" "22" "git" "9418" "socks5" "1080") $scheme -}}
{{-   end -}}
{{- else if eq .kind "grpc" -}}
{{-   if regexMatch $hostPort $a -}}
{{-     $port = regexFind ":[0-9]+$" $a -}}
{{-     $default = "443" -}}
{{-   end -}}
{{- else if eq .kind "git" -}}
{{-   if or (hasPrefix "/" $a) (hasPrefix "." $a) -}}
{{-     $out = "" -}}
{{-   else if regexMatch "^([^/@:]+@)?[^/@:]+:[^0-9]" $a -}}
{{-     $default = "22" -}}
{{-   end -}}
{{- end -}}
{{- $n := atoi (trimPrefix ":" (default $default $port)) -}}
{{- if and (gt $n 0) (le $n 65535) -}}
{{-   $out = toString $n -}}
{{- end -}}
{{- $out -}}
{{- end -}}

{{/*
The ports of every address under .Values.config, as JSON:
{"ports": {"<port>": ["<setting>", …]}, "unread": ["<setting>", …]}.
Setting names and ports only: an address can hold a credential.
A new address setting belongs here (TestEveryAddressIsConsidered).
*/}}
{{- define "runlore.addresses" -}}
{{- $c := .Values.config | default dict -}}
{{- $model := $c.model | default dict -}}
{{- $forge := $c.forge | default dict -}}
{{- $factory := $c.factory | default dict -}}
{{- $catalog := $c.catalog | default dict -}}
{{- $network := $c.network | default dict -}}
{{- $revert := (($c.actions | default dict).revert_pr | default dict).forge | default dict -}}
{{- $gitopsClone := (($c.gitops | default dict).clone | default dict).github_app | default dict -}}
{{- $all := list
      (list "model.base_url" $model.base_url "url")
      (list "model.verify.base_url" ($model.verify | default dict).base_url "url")
      (list "model.chat.base_url" ($model.chat | default dict).base_url "url")
      (list "model.embeddings.base_url" ($model.embeddings | default dict).base_url "url")
      (list "decision_model.base_url" ($c.decision_model | default dict).base_url "url")
      (list "metrics.url" ($c.metrics | default dict).url "url")
      (list "logs.url" ($c.logs | default dict).url "url")
      (list "network.url" $network.url "grpc")
      (list "network.hubble.url" ($network.hubble | default dict).url "grpc")
      (list "sources.alertmanager.url" (($c.sources | default dict).alertmanager | default dict).url "url")
      (list "factory.url" $factory.url "url")
      (list "factory.token_url" $factory.token_url "url")
      (list "factory.verify.alertmanager_url" ($factory.verify | default dict).alertmanager_url "url")
      (list "notify.matrix.homeserver" (($c.notify | default dict).matrix | default dict).homeserver "url")
      (list "forge.github_api_url" $forge.github_api_url "url")
      (list "forge.gitlab.base_url" ($forge.gitlab | default dict).base_url "url")
      (list "gitops.clone.github_app.api_url" $gitopsClone.api_url "url")
      (list "actions.revert_pr.forge.github_api_url" $revert.github_api_url "url")
      (list "actions.revert_pr.forge.gitlab.base_url" ($revert.gitlab | default dict).base_url "url")
      (list "catalog.git.url" ($catalog.git | default dict).url "git")
      (list "catalog.commons.url" ($catalog.commons | default dict).url "git")
-}}
{{- range $i, $s := ($c.mcp | default dict).servers -}}
{{-   $all = append $all (list (printf "mcp.servers[%d].url" $i) ($s | default dict).url "url") -}}
{{- end -}}
{{- range $i, $e := ($c.clusters | default dict).registry -}}
{{-   $entry := $e | default dict -}}
{{-   $all = append $all (list (printf "clusters.registry[%d].server" $i) $entry.server "url") -}}
{{-   $all = append $all (list (printf "clusters.registry[%d].proxy_url" $i) $entry.proxy_url "url") -}}
{{- end -}}
{{- range ($c.source_repos | default dict).allow -}}
{{-   $all = append $all (list "source_repos.allow" . "repo") -}}
{{- end -}}
{{- $ports := dict -}}
{{- $unread := list -}}
{{- range $all -}}
{{-   $name := index . 0 -}}
{{-   $value := index . 1 -}}
{{-   if $value -}}
{{-     $port := include "runlore.addressPort" (dict "value" $value "kind" (index . 2)) -}}
{{-     if eq $port "?" -}}
{{-       $unread = append $unread $name | uniq -}}
{{-     else if $port -}}
{{-       $_ := set $ports $port (append (get $ports $port | default list) $name | uniq) -}}
{{-     end -}}
{{-   end -}}
{{- end -}}
{{- dict "ports" $ports "unread" $unread | toJson -}}
{{- end -}}
