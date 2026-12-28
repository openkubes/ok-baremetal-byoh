# Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
# SPDX-License-Identifier: Apache-2.0
#
# The namespaceSelector of an ExtensionConfig as a kubectl label selector, so that the API server evaluates it:
# kubectl get namespaces -l "$(jq -r -f label-selector.jq extensionconfig.json)". Only two routes are accepted: by
# namespace name (kubernetes.io/metadata.name In [...], the installer adds each workload) or, older installations, by
# the Guard label. Anything else (every namespace, NotIn, other labels) is an error, never an empty string.
(.spec.namespaceSelector // {}) as $s
| if $s == {"matchLabels": {"safety.openkubes.org/in-place-only": "true"}} then "safety.openkubes.org/in-place-only=true"
  elif ($s | keys) == ["matchExpressions"] and ($s.matchExpressions | length) == 1
       and ($s.matchExpressions[0] | keys) == ["key", "operator", "values"]
       and $s.matchExpressions[0].key == "kubernetes.io/metadata.name" and $s.matchExpressions[0].operator == "In"
       and ($s.matchExpressions[0].values | length) > 0
       and all($s.matchExpressions[0].values[]; type == "string" and test("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"))
  then "kubernetes.io/metadata.name in (\($s.matchExpressions[0].values | join(",")))"
  else error("only a route by namespace name or by the Guard label is accepted") end
