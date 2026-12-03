{{- /*
koodam.registryEntry examines the Koodam registry keys of one model item: version, namespaces,
retireAfter and download (docs/model-registry.md). It gives back the registry entry as JSON, or "{}" for an item
with no registry key. The argument is a dict: "m" is the item, "item" is its value path, and
"route" is true for an item of the bundled route list, which must route to its version.
*/ -}}
{{- define "koodam.registryEntry" -}}
{{- $m := .m -}}
{{- $item := .item -}}
{{- $e := dict -}}
{{- if or (hasKey $m "version") (hasKey $m "namespaces") (hasKey $m "retireAfter") (hasKey $m "download") (not .route) -}}
{{- if not (and (kindIs "string" $m.model_name) $m.model_name) -}}
{{- fail (printf "%s.model_name is necessary for an item with a version." $item) -}}
{{- end -}}
{{- $version := get $m "version" -}}
{{- if not (and (kindIs "string" $version) $version) -}}
{{- fail (printf "%s.version is necessary for an item with namespaces, retireAfter or download, and it must be a string." $item) -}}
{{- end -}}
{{- if and .route (ne (toString (dig "litellm_params" "model" "" $m)) $version) -}}
{{- fail (printf "%s.litellm_params.model must be equal to %s.version." $item $item) -}}
{{- end -}}
{{- $e = dict "model" $m.model_name "version" $version -}}
{{- if hasKey $m "namespaces" -}}
{{- $ns := get $m "namespaces" -}}
{{- if or (not (kindIs "slice" $ns)) (not $ns) -}}
{{- fail (printf "%s.namespaces must be a list of namespace names with one item or more." $item) -}}
{{- end -}}
{{- range $ns -}}
{{- if not (and (kindIs "string" .) (regexMatch "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" .)) -}}
{{- fail (printf "%s.namespaces must be a list of namespace names with one item or more." $item) -}}
{{- end -}}
{{- end -}}
{{- $_ := set $e "namespaces" ($ns | uniq) -}}
{{- end -}}
{{- if hasKey $m "retireAfter" -}}
{{- $t := get $m "retireAfter" -}}
{{- if not (and (kindIs "string" $t) (regexMatch "^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})$" $t)) -}}
{{- fail (printf "%s.retireAfter must be an RFC 3339 time, for example 2026-12-01T00:00:00Z." $item) -}}
{{- end -}}
{{- $_ := set $e "retireAfter" $t -}}
{{- end -}}
{{- if hasKey $m "download" -}}
{{- $_ := set $e "download" (include "koodam.registryDownload" (dict "d" (get $m "download") "item" $item) | fromJson) -}}
{{- end -}}
{{- end -}}
{{- $e | toJson -}}
{{- end -}}

{{- /*
koodam.registryDownload examines the download key of one model item: the SHA-256 digest, the size
in bytes, the runtime format and the SPDX license of the file. It gives back the key as JSON. The
model file server serves the file (docs/model-registry.md). The argument is a dict: "d" is the key
and "item" is the value path of the item.
*/ -}}
{{- define "koodam.registryDownload" -}}
{{- $d := .d -}}
{{- $item := printf "%s.download" .item -}}
{{- if not (kindIs "map" $d) -}}
{{- fail (printf "%s must be a map with digest, size, format and license." $item) -}}
{{- end -}}
{{- range $k, $_ := $d -}}
{{- if not (has $k (list "digest" "size" "format" "license")) -}}
{{- fail (printf "%s has the unknown key %s. The keys are digest, size, format and license." $item $k) -}}
{{- end -}}
{{- end -}}
{{- $digest := get $d "digest" -}}
{{- if not (and (kindIs "string" $digest) (regexMatch "^sha256:[0-9a-f]{64}$" $digest)) -}}
{{- fail (printf "%s.digest must be sha256: and 64 lowercase hex digits." $item) -}}
{{- end -}}
{{- $size := get $d "size" -}}
{{- $sizeOK := false -}}
{{- if or (kindIs "int" $size) (kindIs "int64" $size) (kindIs "float64" $size) -}}
{{- $sizeOK = and (eq (float64 (int64 $size)) (float64 $size)) (gt (int64 $size) 0) (le (int64 $size) 9007199254740991) -}}
{{- end -}}
{{- if not $sizeOK -}}
{{- fail (printf "%s.size must be the file size in bytes: an integer from 1 to 9007199254740991." $item) -}}
{{- end -}}
{{- $format := get $d "format" -}}
{{- if not (and (kindIs "string" $format) (regexMatch "^[a-z0-9][a-z0-9._-]{0,31}$" $format)) -}}
{{- fail (printf "%s.format must be 1 to 32 lowercase letters, digits, '.', '_' or '-', for example gguf." $item) -}}
{{- end -}}
{{- $license := get $d "license" -}}
{{- if not (and (kindIs "string" $license) (regexMatch "^[A-Za-z0-9][A-Za-z0-9.+-]{0,63}$" $license)) -}}
{{- fail (printf "%s.license must be an SPDX license identifier, for example Apache-2.0." $item) -}}
{{- end -}}
{{- dict "digest" $digest "size" (int64 $size) "format" $format "license" $license | toJson -}}
{{- end -}}

{{- /*
koodam.modelRegistry gives back the model registry of the install as a JSON list, or "" if no item
has a version. In the bundled mode, the registry comes from the items of the route list of the
zone of the install. In the existing mode, it comes from gateway.models.
*/ -}}
{{- define "koodam.modelRegistry" -}}
{{- $reg := list -}}
{{- if eq .Values.gateway.mode "bundled" -}}
{{- if .Values.gateway.models -}}
{{- fail "gateway.models is for the existing mode. In the bundled mode, set version, namespaces, retireAfter and download on the items of gateway.bundled.litellm.modelList." -}}
{{- end -}}
{{- $reg = (include "koodam.litellmRoutes" . | fromJson).registry -}}
{{- else -}}
{{- $models := .Values.gateway.models | default list -}}
{{- if not (kindIs "slice" $models) -}}
{{- fail "gateway.models must be a list." -}}
{{- end -}}
{{- $names := list -}}
{{- range $i, $m := $models -}}
{{- $item := printf "gateway.models[%d]" $i -}}
{{- if not (kindIs "map" $m) -}}
{{- fail (printf "%s must be a map with model_name and version." $item) -}}
{{- end -}}
{{- if hasKey $m "litellm_params" -}}
{{- fail (printf "%s has litellm_params. gateway.models gives no route: configure the routes in your gateway." $item) -}}
{{- end -}}
{{- $e := include "koodam.registryEntry" (dict "m" $m "item" $item "route" false) | fromJson -}}
{{- if has $e.model $names -}}
{{- fail (printf "%s.model_name %s is in gateway.models more than one time." $item $e.model) -}}
{{- end -}}
{{- $names = append $names $e.model -}}
{{- $reg = append $reg $e -}}
{{- end -}}
{{- end -}}
{{- with $reg }}{{ toJson . }}{{ end -}}
{{- end -}}
