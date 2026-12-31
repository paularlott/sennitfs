# Bucket policies

[Users](users.md) have rights to whole buckets. S3's bucket policies can say more: only some folders, only from some addresses, or everybody without a key.

```bash
sennit bucket policy photos --set policy.json
sennit bucket policy photos            # shows it
sennit bucket policy photos --clear
```

S3's `PutBucketPolicy`, `GetBucketPolicy` and `DeleteBucketPolicy` do the same, for S3 admins. This one lets everybody read what is under `public/`, without a key:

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

**A policy is only for S3.** Mounts, NFS, the web UI and the command line don't look at it. Who may use the bucket there sees all of it, whatever the policy denies.

## With the rights of users

1. **What the policy denies is refused**, to S3 admins as well.
2. Otherwise it is allowed **if the user has the right, or the policy allows it**.
3. Everything else is refused.

- **A policy adds to the rights.** To hold a user to one folder, give them no right to the bucket and allow the folder in the policy, or deny the rest.
- **Admins can always read, replace and delete the policy**, so nobody is locked out for good.
- **What needs an admin can't be given by a policy:** deleting the bucket, its settings, and passing over a lock (`s3:BypassGovernanceRetention`). It can be denied.
- **POSIX permissions** count as well, in buckets that [go by them](buckets.md#permissions). Requests without a key get nothing there, as they have no uid.
- **[Snapshots](snapshots.md) are never opened by a policy**, only by a right to the bucket. What is denied of a file is denied of it in snapshots too.
- **Requests without a key** get only what is allowed to `"*"`, and never the list of buckets.
- **Who may read but not list** is told "access denied" for a key that isn't there, as with S3.
- **It counts at once** on the S3 server that it was set over, and within 5 seconds on others.

## What can be in it

| | |
| --- | --- |
| `Effect` | `Allow`, `Deny` |
| `Principal` | `"*"`, or `{"AWS": ...}` with `"*"`, access keys, and users as `arn:aws:iam:::user/anna`. An account number in between makes no difference |
| `Action` | S3's names, also with `*` and `?`, such as `s3:Get*` |
| `Resource` | The bucket, `arn:aws:s3:::photos`, for lists and settings. Its objects, `arn:aws:s3:::photos/...`, with `*` and `?` |
| `StringEquals`, `StringLike`, `StringEqualsIgnoreCase`, and each with `Not` | Of `aws:username`, and for lists `s3:prefix` and `s3:delimiter` |
| `IpAddress`, `NotIpAddress` | Of `aws:SourceIp` |
| `Bool` | Of `aws:SecureTransport`: whether the S3 server was asked over TLS |

**Everything else is refused** with `MalformedPolicy` and what it was, rather than passed over: `NotPrincipal`, `NotAction`, `NotResource`, roles and accounts, variables like `${aws:username}`, other conditions, and actions that aren't there. So is an action that fits none of the resources. A policy can have 20 KB.

- **Behind a proxy**, the address is the proxy's, and TLS is what the proxy uses to the S3 server. `X-Forwarded-For` isn't believed, as anybody can send it.
- **Versions have actions of their own**, as with S3: who denies `s3:GetObject` has to deny `s3:GetObjectVersion` too. `s3:GetObject*` has both.
- **Uploading with tags or a lock** needs `s3:PutObjectTagging`, `s3:PutObjectRetention` or `s3:PutObjectLegalHold` as well. Copying an object that has tags needs `s3:GetObjectTagging` and `s3:PutObjectTagging`.
- **A user is known by name.** Another one who gets the name later has the same. An access key is only ever one user's.

## ACLs

There are none, as in a bucket of AWS with "bucket owner enforced", the default there. Reading an ACL says that the bucket's owner has everything. `x-amz-acl` can be `private` or `bucket-owner-full-control`, which is so anyway. Others, `x-amz-grant-...`, and `PutBucketAcl` and `PutObjectAcl` are refused with `AccessControlListNotSupported`.
