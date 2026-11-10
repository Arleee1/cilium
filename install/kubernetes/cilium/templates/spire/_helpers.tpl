{{/*
Use the conventional shared root only when independent stores need common trust.
Persistent single-server installations retain their existing CA unless overridden.
*/}}
{{- define "cilium.spire.upstreamSecret" -}}
{{- $server := .Values.encryption.ztunnel.spire.install.server -}}
{{- if $server.ca.upstreamSecret -}}
{{- $server.ca.upstreamSecret -}}
{{- else if and .Values.encryption.ztunnel.spire.ha.enabled (or (gt (int64 (include "cilium.spire.replicas" .)) 1) (not $server.dataStorage.enabled)) -}}
spire-upstream-ca
{{- end -}}
{{- end -}}

{{- define "cilium.spire.agentID" -}}
{{- printf "spiffe://%s/ns/%s/sa/%s" .Values.encryption.ztunnel.spire.trustDomain .Values.encryption.ztunnel.spire.install.namespace .Values.encryption.ztunnel.spire.install.agent.serviceAccount.name -}}
{{- end -}}

{{- define "cilium.spire.replicas" -}}
{{- $ha := .Values.encryption.ztunnel.spire.ha -}}
{{- if not (kindIs "map" $ha) -}}
  {{- fail "encryption.ztunnel.spire.ha must be an object." -}}
{{- end -}}
{{- if not (kindIs "bool" $ha.enabled) -}}
  {{- fail "encryption.ztunnel.spire.ha.enabled must be a boolean." -}}
{{- end -}}
{{- $replicas := 1 -}}
{{- if $ha.enabled -}}
  {{- $replicas = 2 -}}
{{- end -}}
{{- if hasKey $ha "replicas" -}}
  {{- if not $ha.enabled -}}
    {{- fail "encryption.ztunnel.spire.ha.replicas must be omitted when ha.enabled=false." -}}
  {{- end -}}
  {{- if or (kindIs "string" $ha.replicas) (not (regexMatch "^[1-9][0-9]*$" (toString $ha.replicas))) (gt (int64 $ha.replicas) 2147483647) -}}
    {{- fail "encryption.ztunnel.spire.ha.replicas must be an integer between 1 and 2147483647." -}}
  {{- end -}}
  {{- $replicas = $ha.replicas -}}
{{- end -}}
{{- $replicas -}}
{{- end -}}

{{- define "cilium.spire.bootstrapEntries" -}}
{{- $trustDomain := .Values.encryption.ztunnel.spire.trustDomain -}}
{{- $agentID := include "cilium.spire.agentID" . -}}
{{- $entries := list
  (dict "name" (printf "cilium-spire-%s-%s-agent" (include "cilium.namespace" .) .Release.Name) "spec" (dict
    "spiffeID" $agentID "parentID" (printf "spiffe://%s/spire/server" $trustDomain)
    "selectors" (list
      (printf "k8s_psat:cluster:%s" .Values.cluster.name)
      (printf "k8s_psat:agent_ns:%s" .Values.encryption.ztunnel.spire.install.namespace)
      (printf "k8s_psat:agent_sa:%s" .Values.encryption.ztunnel.spire.install.agent.serviceAccount.name))))
  (dict "name" (printf "cilium-spire-%s-%s-ztunnel" (include "cilium.namespace" .) .Release.Name) "spec" (dict
    "spiffeID" (printf "spiffe://%s/ztunnel" $trustDomain) "parentID" $agentID
    "selectors" (list
      (printf "k8s:ns:%s" (include "cilium.namespace" .))
      (printf "k8s:sa:%s" .Values.serviceAccounts.ztunnel.name))))
-}}
{{- $entries | mustToJson -}}
{{- end -}}
