{{- /*
koodam.registryEntry examines the Koodam registry keys of one model item: version, namespaces and
retireAfter (docs/model-registry.md). It gives back the registry entry as JSON, or "{}" for an item
with no registry key. The argument is a dict: "m" is the item, "item" is its value path, and
"route" is true for an item of the bundled route list, which must route to its version.
*/ -}}
{{- define "koodam.registryEntry" -}}
{{- $m := .m -}}
{{- $item := .item -}}
{{- $e := dict -}}
{{- if or (hasKey $m "version") (hasKey $m "namespaces") (hasKey $m "retireAfter") (not .route) -}}
{{- if not (and (kindIs "string" $m.model_name) $m.model_name) -}}
{{- fail (printf "%s.model_name is necessary for an item with a version." $item) -}}
{{- end -}}
{{- $version := get $m "version" -}}
{{- if not (and (kindIs "string" $version) $version) -}}
{{- fail (printf "%s.version is necessary for an item with namespaces or retireAfter, and it must be a string." $item) -}}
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
{{- end -}}
{{- $e | toJson -}}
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
{{- fail "gateway.models is for the existing mode. In the bundled mode, set version, namespaces and retireAfter on the items of gateway.bundled.litellm.modelList." -}}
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
