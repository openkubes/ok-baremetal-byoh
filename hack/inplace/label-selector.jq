# Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
# SPDX-License-Identifier: Apache-2.0
#
# The namespaceSelector of an ExtensionConfig as a kubectl label selector, so that the API server evaluates it:
# kubectl get namespaces -l "$(jq -r -f label-selector.jq extensionconfig.json)". An empty or absent selector
# (every namespace) and an unknown operator are errors, never an empty string.
(.spec.namespaceSelector // {}) as $s
| [($s.matchLabels // {} | to_entries[] | "\(.key)=\(.value)"),
   ($s.matchExpressions // [] | .[]
    | if .operator == "In" then "\(.key) in (\(.values | join(",")))"
      elif .operator == "NotIn" then "\(.key) notin (\(.values | join(",")))"
      elif .operator == "Exists" then .key
      elif .operator == "DoesNotExist" then "!\(.key)"
      else error("unknown selector operator \(.operator)") end)]
| if length == 0 then error("the namespaceSelector selects every namespace") else join(",") end
