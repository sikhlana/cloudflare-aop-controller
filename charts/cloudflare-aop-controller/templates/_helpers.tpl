{{/* The chart's name. */}}
{{- define "cloudflare-aop-controller.name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* The release's fullname: the release name, followed by the chart's unless it already holds it. */}}
{{- define "cloudflare-aop-controller.fullname" -}}
{{- if contains .Chart.Name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/* The chart's name and version, for the helm.sh/chart label. */}}
{{- define "cloudflare-aop-controller.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "cloudflare-aop-controller.selectorLabels" -}}
app.kubernetes.io/name: {{ include "cloudflare-aop-controller.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "cloudflare-aop-controller.labels" -}}
helm.sh/chart: {{ include "cloudflare-aop-controller.chart" . }}
{{ include "cloudflare-aop-controller.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "cloudflare-aop-controller.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "cloudflare-aop-controller.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- required "serviceAccount.name is required when serviceAccount.create is false" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/* The record ConfigMap's name, which the controller writes and the RBAC grants by name. */}}
{{- define "cloudflare-aop-controller.recordName" -}}
{{- default (printf "%s-record" (include "cloudflare-aop-controller.fullname" .)) .Values.record.name }}
{{- end }}

{{/* The lease's name, unique per release in the namespace. */}}
{{- define "cloudflare-aop-controller.leaseID" -}}
{{- default (include "cloudflare-aop-controller.fullname" .) .Values.leaderElection.id }}
{{- end }}

{{- define "cloudflare-aop-controller.caSecretNamespace" -}}
{{- default .Release.Namespace .Values.caSecret.namespace }}
{{- end }}

{{- define "cloudflare-aop-controller.trustBundleNamespace" -}}
{{- default .Release.Namespace .Values.trustBundle.namespace }}
{{- end }}

{{/* Where the config file and the token Secret are mounted. */}}
{{- define "cloudflare-aop-controller.configDir" -}}/etc/cloudflare-aop-controller{{- end }}
{{- define "cloudflare-aop-controller.tokenDir" -}}/var/run/secrets/cloudflare-aop-controller/cloudflare{{- end }}

{{/* The uninstall hook Job's labels: without app.kubernetes.io/name, so neither the Deployment's selector nor the
metrics Service's matches its pod. */}}
{{- define "cloudflare-aop-controller.cleanupLabels" -}}
helm.sh/chart: {{ include "cloudflare-aop-controller.chart" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: cleanup
{{- end }}

{{/* The pod fields the Deployment and the uninstall hook Job share, so they can't drift: its ServiceAccount, pull
secrets, priority, security context, scheduling and the config and token volumes. Affinity stays the Deployment's
alone. */}}
{{- define "cloudflare-aop-controller.podShared" -}}
serviceAccountName: {{ include "cloudflare-aop-controller.serviceAccountName" . }}
{{- with .Values.imagePullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.priorityClassName }}
priorityClassName: {{ . }}
{{- end }}
securityContext:
  {{- toYaml .Values.podSecurityContext | nindent 2 }}
{{- with .Values.nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
volumes:
  - name: config
    configMap:
      name: {{ include "cloudflare-aop-controller.fullname" . }}-config
  - name: cloudflare-token
    secret:
      secretName: {{ required "cloudflare.apiTokenSecret.name is required" .Values.cloudflare.apiTokenSecret.name }}
{{- end }}

{{/* The container fields the Deployment and the uninstall hook Job share: the image, resources, security context and
the config and token mounts. */}}
{{- define "cloudflare-aop-controller.containerShared" -}}
image: "{{ .Values.image.repository }}:{{ .Values.image.tag | default (printf "v%s" .Chart.AppVersion) }}"
imagePullPolicy: {{ .Values.image.pullPolicy }}
resources:
  {{- toYaml .Values.resources | nindent 2 }}
securityContext:
  {{- toYaml .Values.securityContext | nindent 2 }}
volumeMounts:
  - name: config
    mountPath: {{ include "cloudflare-aop-controller.configDir" . }}
    readOnly: true
  # The whole Secret, never a subPath, so a rotated token reaches the controller.
  - name: cloudflare-token
    mountPath: {{ include "cloudflare-aop-controller.tokenDir" . }}
    readOnly: true
{{- end }}

{{/* The controller's namespace, holding its lease and its record, from the downward API: an env list entry. */}}
{{- define "cloudflare-aop-controller.namespaceEnv" -}}
- name: CLOUDFLARE_AOP_CONTROLLER_KUBERNETES_NAMESPACE
  valueFrom:
    fieldRef:
      fieldPath: metadata.namespace
{{- end }}

{{/* A listener's settings in the controller's config file: those set, beside its port. */}}
{{- define "cloudflare-aop-controller.listener" -}}
port: {{ .port }}
{{- with .host }}
host: {{ . | quote }}
{{- end }}
{{- with .shutdownTimeout }}
shutdown_timeout: {{ . | quote }}
{{- end }}
{{- with .tls }}
tls: {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .trustedProxies }}
trusted_proxies: {{- toYaml . | nindent 2 }}
{{- end }}
{{- if not (kindIs "invalid" .publicEndpoint) }}
public_endpoint: {{ .publicEndpoint }}
{{- end }}
{{- end }}

{{/* A RoleBinding granting the Role name in namespace to the controller's ServiceAccount. Takes ctx, name, namespace. */}}
{{- define "cloudflare-aop-controller.roleBinding" }}
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: {{ .name }}
  namespace: {{ .namespace }}
  labels:
    {{- include "cloudflare-aop-controller.labels" .ctx | nindent 4 }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: {{ .name }}
subjects:
  - kind: ServiceAccount
    name: {{ include "cloudflare-aop-controller.serviceAccountName" .ctx }}
    namespace: {{ .ctx.Release.Namespace }}
{{- end }}
