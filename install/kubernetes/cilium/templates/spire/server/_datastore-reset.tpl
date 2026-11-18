{{/* Look for positive evidence of the legacy writer on the claim, not just
one replica or an absent controller-manager ConfigMap. */}}
{{- define "cilium.spire.datastoreReset" -}}
{{- $ctx := index . 0 -}}
{{- $sts := index . 1 -}}
{{- $ns := $ctx.Values.encryption.ztunnel.spire.install.namespace -}}
{{- $containers := $sts.spec.template.spec.containers | default list -}}
{{- $names := list -}}
{{- range $containers -}}{{- $names = append $names .name -}}{{- end -}}
{{- $legacy := has "cilium-init" $names -}}
{{- $ha := has "spire-controller-manager" $names -}}
{{- $claims := $sts.spec.volumeClaimTemplates | default list -}}
{{- if $claims -}}
  {{- $metadata := $sts.metadata | default dict -}}
  {{- $annotations := $metadata.annotations | default dict -}}
  {{- if not (and (eq (get $annotations "meta.helm.sh/release-name") $ctx.Release.Name) (eq (get $annotations "meta.helm.sh/release-namespace") $ctx.Release.Namespace) (eq (get ($metadata.labels | default dict) "app.kubernetes.io/managed-by") "Helm")) -}}
    {{- fail "Cannot establish Helm release ownership of the persistent SPIRE StatefulSet; refusing datastore migration." -}}
  {{- end -}}
  {{- if or (eq $legacy $ha) (not (has "spire-server" $names)) -}}
    {{- fail "Cannot identify the previous SPIRE server mode; refusing datastore migration." -}}
  {{- end -}}
  {{- if $ha -}}
    {{- range $sts.spec.template.spec.initContainers -}}
      {{- if and (eq .name "spire-datastore-reset") (or (ne $sts.status.observedGeneration $metadata.generation) (ne $sts.status.currentRevision $sts.status.updateRevision) (ne $sts.status.readyReplicas $sts.spec.replicas)) -}}
        {{- fail "The SPIRE datastore transition has not finished. Let server-0 finish its rollout or recover the failed upgrade before retrying." -}}
      {{- end -}}
    {{- end -}}
  {{- else -}}
    {{- if not (include "cilium.spire.upstreamSecret" $ctx) -}}
      {{- fail "Resetting persistent SPIRE SQLite state also removes CA records. Pin server.ca.upstreamSecret to the intended existing trust root before enabling HA." -}}
    {{- end -}}
    {{- if not (and (eq (int $sts.spec.replicas) 1) (eq (len $claims) 1) (eq (first $claims).metadata.name "spire-data") $metadata.uid (not $metadata.deletionTimestamp) $sts.status.currentRevision (eq $sts.status.currentRevision $sts.status.updateRevision) (eq $sts.status.observedGeneration $metadata.generation)) -}}
      {{- fail "Cannot identify the legacy single-server SPIRE claim; refusing datastore migration." -}}
    {{- end -}}
    {{- $claim := "spire-data-spire-server-0" -}}
    {{- $pvc := lookup "v1" "PersistentVolumeClaim" $ns $claim -}}
    {{- if not (and $pvc $pvc.metadata.uid (not $pvc.metadata.deletionTimestamp) (eq $pvc.status.phase "Bound") (deepEqual $pvc.spec.accessModes (list "ReadWriteOnce"))) -}}
      {{- fail "SPIRE datastore migration requires the bound ReadWriteOnce server-0 claim; plan an offline migration for other storage." -}}
    {{- end -}}
    {{- $source := dict -}}
    {{- range (lookup "v1" "Pod" $ns "").items -}}
      {{- $pod := . -}}
      {{- range .spec.volumes -}}
        {{- if and .persistentVolumeClaim (eq .persistentVolumeClaim.claimName $claim) -}}
          {{- if or (ne $pod.metadata.name "spire-server-0") (ne .name "spire-data") -}}
            {{- fail "Another pod or volume uses the SPIRE server-0 claim; refusing datastore migration." -}}
          {{- end -}}
          {{- $source = $pod -}}
        {{- end -}}
      {{- end -}}
    {{- end -}}
    {{- $owned := false -}}
    {{- $writer := false -}}
    {{- $bootstrap := false -}}
    {{- $configMount := false -}}
    {{- $configVolume := false -}}
    {{- if $source -}}
      {{- range $source.metadata.ownerReferences -}}
        {{- if and .controller (eq .kind "StatefulSet") (eq .name "spire-server") (eq .uid $metadata.uid) -}}{{- $owned = true -}}{{- end -}}
      {{- end -}}
      {{- range $source.spec.volumes -}}
        {{- if and (eq .name "spire-config") .configMap (eq .configMap.name "spire-server") -}}{{- $configVolume = true -}}{{- end -}}
      {{- end -}}
      {{- range $source.spec.containers -}}
        {{- if eq .name "cilium-init" -}}{{- $bootstrap = true -}}{{- end -}}
        {{- if eq .name "spire-server" -}}
          {{- range .volumeMounts -}}
            {{- if and (eq .name "spire-data") (eq .mountPath "/run/spire/data") (not .subPath) (not .subPathExpr) -}}{{- $writer = true -}}{{- end -}}
            {{- if and (eq .name "spire-config") (eq .mountPath "/run/spire/config") (not .subPath) (not .subPathExpr) -}}{{- $configMount = true -}}{{- end -}}
          {{- end -}}
        {{- end -}}
      {{- end -}}
    {{- end -}}
    {{- if not (and $owned $writer $configMount $configVolume $bootstrap (eq (len $source.spec.containers) 2) $source.metadata.uid $source.spec.nodeName (not $source.metadata.deletionTimestamp) (eq $source.status.phase "Running") (eq (get $source.metadata.labels "controller-revision-hash") $sts.status.currentRevision)) -}}
      {{- fail "Cannot verify the running, release-owned legacy SPIRE writer on server-0; refusing datastore migration." -}}
    {{- end -}}
    {{- $config := lookup "v1" "ConfigMap" $ns "spire-server" -}}
    {{- $annotations := dig "metadata" "annotations" (dict) $config -}}
    {{- $sqlite := regexMatch `(?m)^\s*DataStore "sql" \{\s*plugin_data \{\s*database_type = "sqlite3"\s*connection_string = "/run/spire/data/datastore\.sqlite3"\s*\}\s*\}` (get ($config.data | default dict) "server.conf") -}}
    {{- if not (and (eq (get $annotations "meta.helm.sh/release-name") $ctx.Release.Name) (eq (get $annotations "meta.helm.sh/release-namespace") $ctx.Release.Namespace) $sqlite) -}}
      {{- fail "Cannot verify the release-owned SPIRE server configuration uses the legacy SQLite file." -}}
    {{- end -}}
    {{- printf "%s/%s/%v" $source.metadata.uid $pvc.metadata.uid $ctx.Release.Revision | sha256sum -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{- define "cilium.spire.resetContainer" -}}
{{- $ctx := index . 0 -}}
{{- $mode := index . 2 -}}
{{- $install := $ctx.Values.encryption.ztunnel.spire.install -}}
- name: spire-datastore-reset
  image: {{ include "cilium.image" $install.initImage | quote }}
  imagePullPolicy: {{ $install.initImage.pullPolicy }}
  command:
  - /bin/sh
  - -c
  - |
    {{- $ctx.Files.Get "files/spire/reset-datastore.sh" | nindent 4 }}
  - spire-datastore-reset
  - /run/spire/data
  - {{ index . 1 | quote }}
  - {{ $mode }}
  {{- if eq $mode "reset" }}
  env:
  - name: POD_NAME
    valueFrom:
      fieldRef:
        fieldPath: metadata.name
  {{- end }}
  {{- with $install.server.securityContext }}
  securityContext: {{ toYaml . | nindent 4 }}
  {{- end }}
  volumeMounts:
  - name: spire-data
    mountPath: /run/spire/data
{{- end -}}

{{- define "cilium.spire.resetHooks" -}}
{{- $ctx := index . 0 -}}
{{- $reset := index . 1 -}}
{{- $security := index . 2 -}}
{{/* The hook needs the server's groups, not a kubelet fsGroup ownership
change on a volume that the legacy server is still using. */}}
{{- $hookSecurity := omit $security "fsGroup" "fsGroupChangePolicy" -}}
{{- if hasKey $security "fsGroup" -}}
  {{- $_ := set $hookSecurity "supplementalGroups" (uniq (append ($security.supplementalGroups | default list) $security.fsGroup)) -}}
{{- end -}}
{{- $install := $ctx.Values.encryption.ztunnel.spire.install -}}
{{- range $mode, $event := dict "arm" "pre-upgrade" "rollback" "pre-rollback" }}
---
apiVersion: v1
kind: Pod
metadata:
  name: spire-datastore-{{ $mode }}-{{ $reset | trunc 16 }}
  namespace: {{ $install.namespace }}
  annotations:
    helm.sh/hook: {{ $event }}
    helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded,hook-failed
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  serviceAccountName: {{ $install.server.serviceAccount.name }}
  securityContext: {{ toYaml $hookSecurity | nindent 4 }}
  {{- with $ctx.Values.imagePullSecrets }}
  imagePullSecrets: {{ toYaml . | nindent 4 }}
  {{- end }}
  affinity:
    podAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
      - labelSelector:
          matchLabels:
            statefulset.kubernetes.io/pod-name: spire-server-0
        topologyKey: kubernetes.io/hostname
  {{- with $install.server.tolerations }}
  tolerations: {{ toYaml . | nindent 4 }}
  {{- end }}
  containers:
    {{- include "cilium.spire.resetContainer" (list $ctx $reset $mode) | nindent 4 }}
  volumes:
  - name: spire-data
    persistentVolumeClaim:
      claimName: spire-data-spire-server-0
      readOnly: {{ eq $mode "rollback" }}
{{- end -}}
{{- end -}}
