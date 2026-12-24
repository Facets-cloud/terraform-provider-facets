# facets_access_person

Sets access for an existing user on a Facets control plane. On Facets runners,
use the [mounted credential file](access_role.md#credentials).

If the user has not signed in yet, the provider records a pending binding. Each plan shows an
in-place update and a pending warning. Apply looks up the account and checks
its access before binding it. The control plane may repair Guest roles during
that lookup.

When you first manage an existing user, matching access needs no write. The
provider can apply changes straight away if the user has only first-sign-in
access. This means no group or only `DEFAULT_GROUP`, and no direct role other
than `CC-GUEST`. Apply replaces `DEFAULT_GROUP` membership with the planned
group list when the lists differ. For any other change, import the person by
user ID so the plan shows which access will change.

| Attribute | Meaning |
| --- | --- |
| `email` | Required email of the existing user. |
| `groups` | Required ordered list of group names. The last applicable group can take precedence. |
| `direct_roles` | Optional set of role names when `groups = []`. Defaults to Guest in that case. With nonempty groups, leave this unset so the provider can report the stored roles. |
| `id` | Computed. The user's control-plane ID once the account exists. |
| `create_context` | Computed fingerprint of the control plane reviewed for a new binding. |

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

The provider protects the signed-in identity and people with administrative
access. It refuses `CC-ADMIN`, `ADMIN`, and `USER_ADMIN` as new direct roles.
It also refuses to clear a grouped person's memberships while they have
`CC-ADMIN` stored. Use exact catalog names for new direct roles.

Before updating an existing binding, the provider checks that the live group
memberships and stored roles still match the reviewed plan. Group grants can
change independently of the binding. Review the groups' own plans when their
access changes. The final read and update are separate API requests. Use one
writer per user because a simultaneous edit can be lost.

Some invalid legacy records, such as a null membership or a reference to a
deleted group, require repair in Facets before import. If a group name is
unknown at plan time, review it once its value is available. The provider
checks it during apply.
