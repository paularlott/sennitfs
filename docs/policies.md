# Bucket policies

[Users](users.md) have rights to whole buckets. S3 bucket policies can be more precise: they can give access to only some folders, only from some addresses, or to everybody without a key.

```bash
sennit bucket policy photos --set policy.json
sennit bucket policy photos            # shows the policy
sennit bucket policy photos --clear
```

S3's `PutBucketPolicy`, `GetBucketPolicy` and `DeleteBucketPolicy` do the same, for S3 admins. This policy lets everybody read the files under `public/`, without a key:

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Principal": "*",
    "Action": "s3:GetObject",
    "Resource": "arn:aws:s3:::photos/public/*"
  }]
}
```

**A policy only applies to S3.** Mounts, NFS, the web UI and the command line ignore it. Anyone who can access the bucket in one of those ways sees all of it, whatever the policy denies.

## With the rights of users

1. **Anything the policy denies is refused**, even for S3 admins.
2. Otherwise, a request is allowed **if the user has the right, or the policy allows it**.
3. Everything else is refused.

- **A policy adds to the rights of users.** To limit a user to one folder, either give them no right to the bucket and allow the folder in the policy, or deny everything else in the policy.
- **Admins can always read, replace and delete the policy**, so nobody can be locked out permanently.
- **A policy can't allow actions that need an admin:** deleting the bucket, changing its settings, and bypassing a lock (`s3:BypassGovernanceRetention`). It can deny them.
- **POSIX permissions** also apply, in buckets that [use them](buckets.md#permissions). Requests without a key get no access there, because they have no uid.
- **A policy never gives access to [snapshots](snapshots.md)**. Only a right to the bucket does. If a policy denies access to a file, it also denies access to that file in snapshots.
- **Requests without a key** only get what the policy allows for `"*"`, and never the list of buckets.
- **Users who can read but not list** get "access denied" for a key that doesn't exist, as with S3.
- **A new policy applies immediately** on the S3 server where it was set, and within 5 seconds on the others.

## What can be in it

| | |
| --- | --- |
| `Effect` | `Allow`, `Deny` |
| `Principal` | `"*"`, or `{"AWS": ...}` with `"*"`, access keys, and users as `arn:aws:iam:::user/anna`. An account number between the colons makes no difference |
| `Action` | S3's names, also with `*` and `?`, such as `s3:Get*` |
| `Resource` | The bucket, `arn:aws:s3:::photos`, for lists and settings. Its objects, `arn:aws:s3:::photos/...`, with `*` and `?` |
| `StringEquals`, `StringLike`, `StringEqualsIgnoreCase`, and each with `Not` | For `aws:username`, and for lists also `s3:prefix` and `s3:delimiter` |
| `IpAddress`, `NotIpAddress` | For `aws:SourceIp` |
| `Bool` | For `aws:SecureTransport`: whether the request reached the S3 server over TLS |

**Everything else is refused** with `MalformedPolicy` and the reason, rather than ignored: `NotPrincipal`, `NotAction`, `NotResource`, roles and accounts, variables like `${aws:username}`, other conditions, and actions that don't exist. An action that matches none of the resources is refused too. A policy can be up to 20 KB.

- **Behind a proxy**, the address is that of the proxy, and TLS refers to the connection from the proxy to the S3 server. `X-Forwarded-For` is ignored, because anybody can send it.
- **Versions have their own actions**, as with S3: if you deny `s3:GetObject`, you must also deny `s3:GetObjectVersion`. `s3:GetObject*` covers both.
- **Uploading with tags or a lock** also needs `s3:PutObjectTagging`, `s3:PutObjectRetention` or `s3:PutObjectLegalHold`. Copying an object that has tags needs `s3:GetObjectTagging` and `s3:PutObjectTagging`.
- **Policies identify a user by name.** If another user gets the same name later, the policy applies to them as well. An access key only ever belongs to one user.

## ACLs

ACLs aren't supported, as in an AWS bucket with "bucket owner enforced", which is the default there. Reading an ACL returns that the bucket's owner has full access. `x-amz-acl` can be `private` or `bucket-owner-full-control`, because both match what already applies. Other values, `x-amz-grant-...`, `PutBucketAcl` and `PutObjectAcl` are refused with `AccessControlListNotSupported`.
