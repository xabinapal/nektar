{{- define "nektar.container" -}}
{{- $healthPort := ternary 9081 9082 .agent -}}
imagePullPolicy: {{ .Values.imagePullPolicy }}
ports:
  - name: health
    containerPort: {{ $healthPort }}
    hostPort: {{ $healthPort }}
securityContext:
  runAsNonRoot: true
  readOnlyRootFilesystem: true
  allowPrivilegeEscalation: false
  capabilities:
    drop: ["ALL"]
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
