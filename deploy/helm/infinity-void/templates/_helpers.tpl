{{/* The longest suffix is "-ratelimitd", and a Service's name may have 63 characters. */}}
{{- define "iv.fullname" -}}
{{- $name := .Release.Name -}}
{{- if not (contains .Chart.Name $name) }}{{ $name = printf "%s-%s" $name .Chart.Name }}{{ end -}}
{{- if not (regexMatch "^[a-z]" $name) }}{{ fail "the release's name must start with a letter: Kubernetes before 1.36 refuses other Service names" }}{{ end -}}
{{- $name | replace "." "-" | trunc 52 | trimSuffix "-" -}}
{{- end }}

{{/* The helpers below take (dict "root" $ "component" "gateway"). */}}

{{/* Never add anything that changes: Kubernetes refuses to update a selector. */}}
{{- define "iv.selector" -}}
app.kubernetes.io/name: {{ .root.Chart.Name }}
app.kubernetes.io/instance: {{ .root.Release.Name | quote }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{- define "iv.metadata" -}}
name: {{ include "iv.fullname" .root }}-{{ .component }}
namespace: {{ .root.Release.Namespace | quote }}
labels:
  {{- include "iv.selector" . | nindent 2 }}
  app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
  app.kubernetes.io/managed-by: {{ .root.Release.Service }}
  helm.sh/chart: {{ .root.Chart.Name }}-{{ .root.Chart.Version | replace "+" "_" }}
{{- end }}

{{- define "iv.image" -}}
{{- with .Values.image -}}
{{- if and .tag .digest }}{{ fail "image.tag has no effect while image.digest is set: set image.digest to \"\" too" }}{{ end -}}
{{- if .digest }}{{ .repository }}@{{ .digest }}{{ else }}{{ .repository }}:{{ .tag | default $.Chart.AppVersion }}{{ end -}}
{{- end -}}
{{- end }}

{{/* A checked and quoted Secret name: (dict "setting" "secrets.pepper" "name" "iv-pepper"). Errors don't repeat the value. */}}
{{- define "iv.secretName" -}}
{{- if not .name }}{{ fail (printf "%s is required: the name of an existing Secret (see values.yaml)" .setting) }}{{ end -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$" .name) }}{{ fail (printf "%s must be the name of a Secret, not the secret itself" .setting) }}{{ end -}}
{{- .name | quote -}}
{{- end }}

{{/* The same for .Values.secrets: (dict "root" $ "setting" "pepper"). */}}
{{- define "iv.secret" -}}
{{- include "iv.secretName" (dict "setting" (printf "secrets.%s" .setting) "name" (index .root.Values.secrets .setting)) -}}
{{- end }}

{{/* The three parts of extraCA.configMap in a pod: empty without it. */}}
{{- define "iv.extraCAEnv" -}}
{{- if .Values.extraCA.configMap -}}
# Once SSL_CERT_FILE is set, Go finds the public authorities only through the first folder.
- {name: SSL_CERT_DIR, value: "/etc/ssl/certs:/etc/infinity-void/extra-ca"}
{{- end }}
{{- end }}
{{- define "iv.extraCAMount" -}}
{{- if .Values.extraCA.configMap -}}
- {name: extra-ca, mountPath: /etc/infinity-void/extra-ca, readOnly: true}
{{- end }}
{{- end }}
{{- define "iv.extraCAVolume" -}}
{{- with .Values.extraCA.configMap }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$" .) }}{{ fail "extraCA.configMap must be the name of a ConfigMap, not the certificate itself" }}{{ end -}}
- name: extra-ca
  configMap: {name: {{ quote . }}, items: [{key: ca.crt, path: ca.crt}]}
{{- end }}
{{- end }}

{{- define "iv.podSecurity" -}}
automountServiceAccountToken: false
enableServiceLinks: false # a release named "iv" would inject variables such as IV_VALKEY_PORT
securityContext:
  runAsNonRoot: true
  runAsUser: {{ . }}
  runAsGroup: {{ . }}
  fsGroup: {{ . }}
  seccompProfile: {type: RuntimeDefault}
{{- end }}

{{- define "iv.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities: {drop: [ALL]}
{{- end }}

{{/* What the Deployments of all three programs have in common. */}}
{{- define "iv.rollout" -}}
strategy:
  rollingUpdate: {maxUnavailable: 0, maxSurge: 1}
selector:
  matchLabels:
    {{- include "iv.selector" . | nindent 4 }}
{{- end }}

{{- define "iv.podScheduling" -}}
{{ include "iv.podSecurity" 65532 }}
# 5s until load balancers have noticed (preStop), then a drain of up to 10s.
terminationGracePeriodSeconds: 30
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: kubernetes.io/hostname
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels:
        {{- include "iv.selector" . | nindent 8 }}
{{- end }}

{{- define "iv.container" -}}
name: {{ .component }}
image: {{ include "iv.image" .root }}
command: [/{{ .component }}]
securityContext:
  {{- include "iv.containerSecurity" . | nindent 2 }}
lifecycle:
  preStop: {sleep: {seconds: 5}}
{{- with (index .root.Values .component).resources }}
resources:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end }}

{{- define "iv.pepperEnv" -}}
- name: IV_KEY_PEPPER
  valueFrom: {secretKeyRef: {name: {{ include "iv.secret" (dict "root" . "setting" "pepper") }}, key: IV_KEY_PEPPER}}
{{- end }}

{{- define "iv.budget" -}}
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  {{- include "iv.metadata" . | nindent 2 }}
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      {{- include "iv.selector" . | nindent 6 }}
{{- end }}

{{/* The Service of a program: (dict "root" $ "component" "gateway" "port" 80 "target" "http"). */}}
{{- define "iv.service" -}}
apiVersion: v1
kind: Service
metadata:
  {{- include "iv.metadata" . | nindent 2 }}
spec:
  type: {{ .type | default "ClusterIP" }}
  {{- if and (eq .component "gateway") (ne .type "ClusterIP") }}
  # Keeps the client's address. By default Kubernetes replaces it, and all clients would share one per-IP limit.
  externalTrafficPolicy: Local
  {{- end }}
  selector:
    {{- include "iv.selector" . | nindent 4 }}
  ports:
    - {name: {{ .target }}, port: {{ .port }}, targetPort: {{ .target }}}
{{- end }}

{{/* The Deployment of a data-plane program that follows ivcontrol: (dict "root" $ "component" "gateway" "portName" "http"). */}}
{{- define "iv.node" -}}
{{- $v := .root.Values -}}
{{- $own := index $v .component -}}
{{- if eq (int $own.port) (int $own.metricsPort) }}{{ fail (printf "%s.port and %s.metricsPort must differ" .component .component) }}{{ end -}}
{{- if or (eq (int $own.port) 8070) (eq (int $own.metricsPort) 8070) }}{{ fail (printf "%s: port 8070 is taken by the health checks" .component) }}{{ end -}}
apiVersion: apps/v1
kind: Deployment
metadata:
  {{- include "iv.metadata" . | nindent 2 }}
spec:
  {{- if not (dig "autoscaling" "enabled" false $own) }}
  replicas: {{ $own.replicas }}
  {{- end }}
  {{- include "iv.rollout" . | nindent 2 }}
  template:
    metadata:
      labels:
        {{- include "iv.selector" . | nindent 8 }}
    spec:
      {{- include "iv.podScheduling" . | nindent 6 }}
      containers:
        - {{- include "iv.container" . | nindent 10 }}
          args:
            - -control-url={{ ternary "https" "http" (ne $v.ivcontrol.tls.secretName "") }}://{{ include "iv.fullname" .root }}-ivcontrol.{{ .root.Release.Namespace }}.svc:8090
            {{- if not $v.ivcontrol.tls.secretName }}
            - -control-allow-plaintext
            {{- end }}
            - -state-dir=/var/lib/infinity-void
            - -health-listen=:8070
          env:
            {{- include "iv.pepperEnv" .root | nindent 12 }}
            - name: IV_NODE_KEY
              valueFrom: {secretKeyRef: {name: {{ include "iv.secret" (dict "root" .root "setting" "nodeKey") }}, key: IV_NODE_KEY}}
            {{- if $v.secrets.valkey }}
            {{- $valkey := include "iv.secret" (dict "root" .root "setting" "valkey") }}
            - name: IV_VALKEY_USERNAME
              valueFrom: {secretKeyRef: {name: {{ $valkey }}, key: IV_VALKEY_USERNAME, optional: true}}
            - name: IV_VALKEY_PASSWORD
              valueFrom: {secretKeyRef: {name: {{ $valkey }}, key: IV_VALKEY_PASSWORD}}
            {{- end }}
            {{- if $v.valkey.tls }}
            - {name: IV_VALKEY_TLS, value: "true"}
            {{- end }}
            {{- if $v.ivcontrol.tls.ca }}
            # Go adds this file to the public authorities in the image's /etc/ssl/certs.
            - {name: SSL_CERT_FILE, value: /etc/infinity-void/control-ca/ca.crt}
            {{- end }}
            {{- with include "iv.extraCAEnv" .root }}{{ . | nindent 12 }}{{ end }}
            {{- with $own.extraEnv }}
            {{- toYaml . | nindent 12 }}
            {{- end }}
          ports:
            - {name: {{ .portName }}, containerPort: {{ $own.port }}}
            - {name: metrics, containerPort: {{ $own.metricsPort }}}
            - {name: health, containerPort: 8070}
          # /healthz answers while the node waits for its first config, so that wait never restarts it.
          livenessProbe:
            httpGet: {path: /healthz, port: health}
          readinessProbe:
            httpGet: {path: /readyz, port: health}
            periodSeconds: 2
          volumeMounts:
            - {name: state, mountPath: /var/lib/infinity-void}
            {{- if $v.ivcontrol.tls.ca }}
            - {name: control-ca, mountPath: /etc/infinity-void/control-ca, readOnly: true}
            {{- end }}
            {{- with include "iv.extraCAMount" .root }}{{ . | nindent 12 }}{{ end }}
      volumes:
        # The last good config, for a container that restarts while ivcontrol is down.
        - {name: state, emptyDir: {}}
        {{- if $v.ivcontrol.tls.ca }}
        - name: control-ca
          secret: {secretName: {{ include "iv.secretName" (dict "setting" "ivcontrol.tls.secretName" "name" $v.ivcontrol.tls.secretName) }}, items: [{key: ca.crt, path: ca.crt}]}
        {{- end }}
        {{- with include "iv.extraCAVolume" .root }}{{ . | nindent 8 }}{{ end }}
{{- end }}
