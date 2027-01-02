{{/* Shared required-value helper: fails rendering when a digest/secret ref/value is missing. */}}
{{- define "webdeploy.required" -}}
{{- required (printf "%s is required" .msg) .value -}}
{{- end -}}

{{- define "platform.image" -}}
{{- $svc := .svc -}}
{{- $digest := index .root.Values.imageDigests $svc -}}
{{- $checked := include "webdeploy.required" (dict "msg" (printf "imageDigests.%s is required" $svc) "value" $digest) -}}
{{- $registry := trimSuffix "/" .root.Values.imageRegistry -}}
{{- printf "%s/%s/%s@%s" $registry .root.Release.Namespace $svc $checked -}}
{{- end -}}

{{- define "platform.secretName" -}}
{{- include "webdeploy.required" (dict "msg" "secrets.database is required" "value" .Values.secrets.database) -}}
{{- end -}}

{{- define "platform.env" -}}
{{- $root := .root -}}
{{- $svc := .svc -}}
{{- $dbSecret := include "platform.secretName" $root -}}
{{- $tokenSecret := include "webdeploy.required" (dict "msg" "secrets.serviceTokens is required" "value" $root.Values.secrets.serviceTokens) -}}
{{- $publicOrigin := include "webdeploy.required" (dict "msg" "publicOrigin is required (derived from .env DOMAIN by k3s/deploy.sh)" "value" $root.Values.publicOrigin) -}}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ $dbSecret }}
      key: {{ $svc | upper }}_DATABASE_URL
- name: DATABASE_MAX_OPEN_CONNS
  value: {{ $root.Values.database.maxOpenConns | quote }}
- name: DATABASE_MAX_IDLE_CONNS
  value: {{ $root.Values.database.maxIdleConns | quote }}
- name: DATABASE_LOCK_MAX_CONNS
  value: {{ $root.Values.database.lockMaxConns | quote }}
- name: PGSSLROOTCERT
  value: /etc/pgo-ca/ca.crt
{{- if eq $svc "auth" }}
- name: AUTH_PORT
  value: "8082"
- name: AUTH_KEY_DIR
  value: /app/data/auth/keys
- name: AUTH_ISSUER
  value: {{ $publicOrigin | quote }}
- name: AUTH_API_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $tokenSecret }}
      key: AUTH_API_TOKEN
{{- else if eq $svc "media" }}
- name: MEDIA_PORT
  value: "8081"
- name: MEDIA_DATA_DIR
  value: {{ printf "%s/data" ($root.Values.media.mountPath | default "/var/lib/media") | quote }}
- name: MEDIA_TMP_DIR
  value: {{ printf "%s/tmp" ($root.Values.media.mountPath | default "/var/lib/media") | quote }}
- name: MEDIA_UPLOAD_CHUNK_BYTES
  value: "8388608"
- name: MEDIA_UPLOAD_STALL_TIMEOUT
  value: 30s
- name: MEDIA_UPLOAD_REQUEST_MAX_DURATION
  value: 5m
- name: MEDIA_UPLOAD_FINISH_MAX_DURATION
  value: 30m
- name: MEDIA_UPLOAD_LEASE_TTL
  value: 60s
- name: MEDIA_UPLOAD_SESSION_TTL
  value: 24h
- name: MEDIA_UPLOAD_TERMINAL_RETENTION
  value: 24h
- name: MEDIA_API_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $tokenSecret }}
      key: MEDIA_API_TOKEN
- name: AUTH_SERVICE_URL
  value: http://auth:8082
{{- else if eq $svc "message" }}
- name: MESSAGE_PORT
  value: "8084"
- name: MESSAGE_API_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $tokenSecret }}
      key: MESSAGE_API_TOKEN
- name: MESSAGE_CURSOR_KEY
  valueFrom:
    secretKeyRef:
      name: {{ $tokenSecret }}
      key: MESSAGE_CURSOR_KEY
- name: AUTH_SERVICE_URL
  value: http://auth:8082
- name: PUBLIC_ORIGIN
  value: {{ $publicOrigin | quote }}
{{- else if eq $svc "speech" }}
- name: SPEECH_PORT
  value: "8083"
- name: PUBLIC_ORIGIN
  value: {{ $publicOrigin | quote }}
- name: SPEECH_AUTH_SERVICE_URL
  value: http://auth:8082
- name: SPEECH_API_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $tokenSecret }}
      key: SPEECH_API_TOKEN
{{- end }}
{{- end -}}
