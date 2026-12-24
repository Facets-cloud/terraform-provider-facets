# facets_access_person

Sets access for an existing user on a Facets control plane. If the user has not
signed in yet, the provider records a pending binding and warns. After the user
signs in, the next plan shows their live access and any changes to apply.

When you first manage an existing user, matching access needs no write. The
provider can apply changes straight away if the user has only first-sign-in
access. This means no group or only `DEFAULT_GROUP`, and no direct role other
than `CC-GUEST`. For any other change, import the person by user ID so the plan
shows which access will change.

| Attribute | Meaning |
| --- | --- |
| `email` | Required email of the existing user. |
| `groups` | Required ordered list of group names. The last applicable group can take precedence. |
| `direct_roles` | Optional set of role names when `groups = []`. Defaults to Guest in that case. With nonempty groups, leave this unset so the provider can report the stored roles. |
| `id` | Computed. The user's control-plane ID once the account exists. |

Release the groups before binding a person to them. Use resource references in
`groups` when Terraform manages those groups in the same configuration.

Import with the user ID. For a groupless user with direct roles, include the
existing roles in `direct_roles` to get a clean plan.

```shell
terraform import facets_access_person.reader USER_ID
```

To remove a binding for an existing user, first apply `groups = []` without
`direct_roles`. This clears all group bindings and leaves only `CC-GUEST`.
Then remove the resource from configuration. The provider also allows removal
when the user is gone or still pending. The Facets user account stays in place.

The provider protects the signed-in identity, groupless users with direct
`CC-ADMIN`, and people in groups that grant admin access. It refuses to assign
admin access through this resource.
