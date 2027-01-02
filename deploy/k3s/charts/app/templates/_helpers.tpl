{{- define "webdeploy.required" -}}
{{- required (printf "%s is required" .msg) .value -}}
{{- end -}}

{{- define "app.image" -}}
{{- $svc := .svc -}}
{{- $digest := index .root.Values.imageDigests $svc -}}
{{- $checked := include "webdeploy.required" (dict "msg" (printf "imageDigests.%s is required" $svc) "value" $digest) -}}
{{- $registry := trimSuffix "/" .root.Values.imageRegistry -}}
{{- printf "%s/%s/%s@%s" $registry .root.Release.Namespace $svc $checked -}}
{{- end -}}

{{- define "app.publicOrigin" -}}
{{- include "webdeploy.required" (dict "msg" "publicOrigin is required (derived from .env DOMAIN by k3s/deploy.sh)" "value" .Values.publicOrigin) -}}
{{- end -}}

{{- define "app.secret" -}}
{{- include "webdeploy.required" (dict "msg" .msg "value" .value) -}}
{{- end -}}

{{- define "app.dbEnv" -}}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ include "app.secret" (dict "msg" "secrets.database is required" "value" .Values.secrets.database) }}
      key: APP_DATABASE_URL
- name: DATABASE_MAX_OPEN_CONNS
  value: {{ .Values.database.maxOpenConns | quote }}
- name: DATABASE_MAX_IDLE_CONNS
  value: {{ .Values.database.maxIdleConns | quote }}
- name: DATABASE_LOCK_MAX_CONNS
  value: {{ .Values.database.lockMaxConns | quote }}
- name: PGSSLROOTCERT
  value: /etc/pgo-ca/ca.crt
{{- end -}}

{{- define "app.runtimeEnv" -}}
{{- $tokens := include "app.secret" (dict "msg" "secrets.serviceTokens is required" "value" .Values.secrets.serviceTokens) -}}
{{- $runtime := include "app.secret" (dict "msg" "secrets.appRuntime is required" "value" .Values.secrets.appRuntime) -}}
{{- $origin := include "app.publicOrigin" . -}}
{{ include "app.dbEnv" . }}
- name: APP_SERVER_PORT
  value: "3000"
- name: AUTH_SERVICE_URL
  value: http://auth:8082
- name: AUTH_API_TOKEN
  valueFrom: {secretKeyRef: {name: {{ $tokens }}, key: AUTH_API_TOKEN}}
- name: PUBLIC_ORIGIN
  value: {{ $origin | quote }}
{{- if has "media" .Values.composition.services }}
- name: MEDIA_SERVICE_URL
  value: http://media:8081
- name: MEDIA_API_TOKEN
  valueFrom: {secretKeyRef: {name: {{ $tokens }}, key: MEDIA_API_TOKEN}}
{{- end }}
{{- if has "message" .Values.composition.services }}
- name: MESSAGE_SERVICE_URL
  value: http://message:8084
- name: MESSAGE_API_TOKEN
  valueFrom: {secretKeyRef: {name: {{ $tokens }}, key: MESSAGE_API_TOKEN}}
- name: MESSAGE_CONTENT_KEY
  valueFrom: {secretKeyRef: {name: {{ $runtime }}, key: MESSAGE_CONTENT_KEY}}
- name: MESSAGE_CONTENT_PREVIOUS_KEYS
  valueFrom: {secretKeyRef: {name: {{ $runtime }}, key: MESSAGE_CONTENT_PREVIOUS_KEYS, optional: true}}
- name: MESSAGE_CONTENT_MAX_KEYS
  valueFrom: {secretKeyRef: {name: {{ $runtime }}, key: MESSAGE_CONTENT_MAX_KEYS, optional: true}}
{{- end }}
{{- if has "speech" .Values.composition.services }}
- name: SPEECH_SERVICE_URL
  value: http://speech:8083
- name: SPEECH_API_TOKEN
  valueFrom: {secretKeyRef: {name: {{ $tokens }}, key: SPEECH_API_TOKEN}}
{{- end }}
{{- end -}}
