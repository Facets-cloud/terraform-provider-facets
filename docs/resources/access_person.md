# facets_access_person

Sets access for an existing user on a Facets control plane. If the user has not
signed in yet, the provider records a pending binding. Each plan shows an
in-place update and a pending warning. Apply looks up the account and checks
its access before binding it. The control plane may repair Guest roles during
that lookup.

When you first manage an existing user, matching access needs no write. The
provider can apply changes straight away if the user has only first-sign-in
access. This means no group or only `DEFAULT_GROUP`, and no direct role other
than `CC-GUEST`. Apply can replace `DEFAULT_GROUP` membership only while the
group still has its original Viewer role, unrestricted scopes, and no
additional or environment roles. If the default group has been customized,
import the person by user ID to review the access change.

| Attribute | Meaning |
| --- | --- |
| `email` | Required email of the existing user. |
| `groups` | Required ordered list of group names. The last applicable group can take precedence. |
| `direct_roles` | Optional set of role names when `groups = []`. Defaults to Guest in that case. With nonempty groups, leave this unset so the provider can report the stored roles. |
| `id` | Computed. The user's control-plane ID once the account exists. |
| `create_context` | Computed fingerprint of the control plane reviewed for a new binding. |
| `reviewed_groups` | Computed fingerprints of the destination groups known during planning. |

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
access changes. If a group name now refers to a different group than it did
when you planned, review a new plan before applying. Groups that do not exist
at plan time can be created in the same apply. The final read and update are
separate API requests. Use one writer per user because a simultaneous edit
can be lost. If the update succeeds and the provider cannot read it back,
check the person's access in Facets before retrying.

Some invalid legacy records, such as a null membership or a reference to a
deleted group, require repair in Facets before import. If a group name is
unknown at plan time, review it once its value is available. The provider
checks it during apply.
