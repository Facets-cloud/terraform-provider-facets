# facets_access_role

Manages a custom role on one Facets control plane. Configure the provider with
`control_plane_url` (an HTTPS origin), `control_plane_username`, and the
sensitive `control_plane_token`. See the [access example](../../examples/access/main.tf).

| Attribute | Meaning |
| --- | --- |
| `name` | Required. Canonical role name. Changing it replaces the role. |
| `permissions` | Required set of permission keys. Include any required child permissions. |
| `description` | Optional description. Defaults to an empty string. |
| `k8s_role` | Optional Kubernetes role name. Defaults to an empty string. |
| `k8s_cluster_role` | Optional Kubernetes cluster role name. Defaults to an empty string. |
| `id` | Computed. The canonical role name. |
| `create_context` | Computed. Fingerprint of the control plane that the create plan was reviewed against. |

Import with the exact role name.

```shell
terraform import facets_access_role.reader project-reader
```

After importing a role with custom Raptor permissions, matching configuration
plans cleanly. The provider refuses updates to that role. It also refuses
updates that change the Kubernetes permission keys of an existing role. The role
used by the signed-in identity is protected. Move group references before
deleting a role.
