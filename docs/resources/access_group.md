# facets_access_group

Manages a user group on one Facets control plane. Configure the provider with
`control_plane_url` and `control_plane_username`. On Facets runners, use the
[mounted credential file](access_role.md#credentials).

| Attribute | Meaning |
| --- | --- |
| `name` | Required group name. |
| `base_role` | Required canonical name of a base role. |
| `additional_roles` | Optional set of additional role names. Defaults to an empty set. |
| `environment_roles` | Optional map from environment IDs to role names. Defaults to an empty map. |
| `projects` | Required set of project names. |
| `environment_ids` | Required set of environment IDs. |
| `accounts` | Required set of account IDs. |
| `resource_group_ids` | Required set of resource group IDs. |
| `allow_unrestricted_scope` | Optional. Set to `true` to acknowledge any empty scope set. Defaults to `false`. |
| `description` | Optional description. Defaults to an empty string. |
| `id` | Computed. The stable control-plane group ID. |
| `create_context` | Computed. Fingerprint of the control plane that the create plan was reviewed against. |

An empty scope set leaves that scope unrestricted. Resource group restrictions
must cover every selected project with resources. Check all scope sets before
applying.

Import with the group ID. When importing a group with an empty scope, include
`allow_unrestricted_scope = true` in the matching configuration.

```shell
terraform import facets_access_group.readers GROUP_ID
```

The provider protects `DEFAULT_GROUP`, `admins`, and groups of the signed-in
identity. It also prevents renaming or deleting `developer`, `developers`, and `viewers`.
A renamed group must have a unique name, ignoring case. You can import groups
that grant `CC-ADMIN`, `ADMIN`, or `USER_ADMIN` and plan with matching
configuration. The provider refuses writes to those groups.
For an existing name or a create with an unclear result, find the group in
Facets and confirm ownership before importing it.
