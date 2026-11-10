{{/*
Use the conventional shared root only when independent stores need common trust.
Persistent single-server installations retain their existing CA unless overridden.
*/}}
{{- define "cilium.spire.upstreamSecret" -}}
{{- $server := .Values.encryption.ztunnel.spire.install.server -}}
{{- if $server.ca.upstreamSecret -}}
{{- $server.ca.upstreamSecret -}}
{{- else if and .Values.encryption.ztunnel.spire.useCRD (or (gt (int64 $server.replicas) 1) (not $server.dataStorage.enabled)) -}}
spire-upstream-ca
{{- end -}}
{{- end -}}

{{- define "cilium.spire.agentID" -}}
{{- printf "spiffe://%s/ns/%s/sa/%s" .Values.encryption.ztunnel.spire.trustDomain .Values.encryption.ztunnel.spire.install.namespace .Values.encryption.ztunnel.spire.install.agent.serviceAccount.name -}}
{{- end -}}
