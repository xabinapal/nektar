{{- define "nektar.container" -}}
{{- $healthPort := ternary 9081 9082 .agent -}}
imagePullPolicy: {{ .Values.imagePullPolicy }}
ports:
  - name: health
    containerPort: {{ $healthPort }}
    hostPort: {{ $healthPort }}
securityContext:
  {{- if .agent }}
  # The container runtime drops effective capabilities on nonroot exec.
  runAsUser: 0
  {{- else }}
  runAsNonRoot: true
  {{- end }}
  readOnlyRootFilesystem: true
  allowPrivilegeEscalation: false
  capabilities:
    drop: ["ALL"]
    {{- if .agent }}
    add: ["NET_ADMIN"]
    {{- end }}
  seccompProfile:
    type: RuntimeDefault
livenessProbe:
  httpGet:
    path: /healthz
    port: health
readinessProbe:
  httpGet:
    path: /readyz
    port: health
{{- end }}
