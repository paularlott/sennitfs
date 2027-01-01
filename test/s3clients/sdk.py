# boto3 against a cluster, through two S3 servers.
# Run by test/s3clients.sh, in a container.
import hashlib, io, os, sys, threading, time, traceback, urllib.request
from concurrent.futures import ThreadPoolExecutor
import boto3, botocore
from boto3.s3.transfer import TransferConfig
from botocore.config import Config
from botocore.exceptions import ClientError

def client(url, **kw):
    kw.setdefault("retries", {"total_max_attempts": 1})
    return boto3.client("s3", endpoint_url=url, aws_access_key_id=os.environ["KEY"], aws_secret_access_key=os.environ["SECRET"],
        region_name="us-east-1", config=Config(s3={"addressing_style": "path"}, signature_version="s3v4", max_pool_connections=40, **kw))

a, b = client(os.environ["A"]), client(os.environ["B"])
B, fails = "boto-test", 0
tests = []
def test(f): tests.append(f); return f
def code(want, f, *x, **k):
    try: f(*x, **k)
    except ClientError as e:
        got = e.response["Error"]["Code"]
        assert got == want, f"{got}, want {want}"
        return
    assert False, f"worked, want {want}"
def get(c, k, **kw): return c.get_object(Bucket=B, Key=k, **kw)["Body"].read()

class Stream:  # can't be rewound, so it is sent with a trailer
    def __init__(s, d): s.f, s.d = io.BytesIO(d), d
    def read(s, n=-1): return s.f.read(n)
    def tell(s): return s.f.tell()
    def seek(s, *x): return s.f.seek(*x)

@test
def small_and_empty():
    for n in (0, 1, 65535, 65536, 65537, 1 << 20, 5000001):
        d = os.urandom(n); r = a.put_object(Bucket=B, Key=f"s/{n}", Body=d)
        assert r["ETag"] == f'"{hashlib.md5(d).hexdigest()}"'
        assert get(b, f"s/{n}", ChecksumMode="ENABLED") == d
@test
def streams_with_trailers():
    for alg in ("CRC32", "SHA1", "SHA256"):
        d = os.urandom(3000017)
        r = a.put_object(Bucket=B, Key=f"t/{alg}", Body=Stream(d), ChecksumAlgorithm=alg)
        assert r.get("Checksum" + alg), r
        assert get(b, f"t/{alg}", ChecksumMode="ENABLED") == d
@test
def older_settings():
    for kw in ({"request_checksum_calculation": "when_required", "response_checksum_validation": "when_required"},
               {"request_checksum_calculation": "when_supported"}):
        c = client(os.environ["A"], **kw)
        c.put_object(Bucket=B, Key="old", Body=b"x" * 100000); assert get(b, "old") == b"x" * 100000
        c.delete_objects(Bucket=B, Delete={"Objects": [{"Key": "old"}]})
@test
def multipart():
    d = os.urandom(40000003); cfg = TransferConfig(multipart_threshold=5 << 20, multipart_chunksize=5 << 20, max_concurrency=8)
    a.upload_fileobj(io.BytesIO(d), B, "big", Config=cfg, ExtraArgs={"Metadata": {"colour": "blue"}})
    o = io.BytesIO(); b.download_fileobj(B, "big", o, Config=cfg); assert o.getvalue() == d
    h = b.head_object(Bucket=B, Key="big"); assert h["ETag"].endswith('-8"') and h["Metadata"]["colour"] == "blue"
    b.copy({"Bucket": B, "Key": "big"}, B, "big2", Config=cfg); assert get(a, "big2") == d
    assert get(b, "big", PartNumber=1) == d  # the sizes of parts aren't kept
    code("InvalidPartNumber", b.get_object, Bucket=B, Key="big", PartNumber=2)
    x = b.get_object_attributes(Bucket=B, Key="big", ObjectAttributes=["ETag", "ObjectSize"]); assert x["ObjectSize"] == len(d) and x["ETag"] == h["ETag"].strip('"')
@test
def multipart_by_hand():
    u = a.create_multipart_upload(Bucket=B, Key="hand")["UploadId"]; k = dict(Bucket=B, Key="hand", UploadId=u)
    d = [os.urandom(5 << 20), os.urandom(5 << 20), b"end"]
    with ThreadPoolExecutor(3) as x: e = list(x.map(lambda i: (a, b)[i % 2].upload_part(PartNumber=i + 1, Body=d[i], **k)["ETag"], range(3)))
    assert [p["PartNumber"] for p in b.list_parts(**k)["Parts"]] == [1, 2, 3]
    assert u in [x["UploadId"] for x in b.list_multipart_uploads(Bucket=B)["Uploads"]]
    code("InvalidPart", a.complete_multipart_upload, MultipartUpload={"Parts": [{"PartNumber": 1, "ETag": '"00"'}]}, **k)
    code("InvalidPartOrder", a.complete_multipart_upload, MultipartUpload={"Parts": [{"PartNumber": 2, "ETag": e[1]}, {"PartNumber": 1, "ETag": e[0]}]}, **k)
    b.complete_multipart_upload(MultipartUpload={"Parts": [{"PartNumber": i + 1, "ETag": e[i]} for i in range(3)]}, **k)
    assert get(a, "hand") == b"".join(d)
    u = a.create_multipart_upload(Bucket=B, Key="hand")["UploadId"]; b.abort_multipart_upload(Bucket=B, Key="hand", UploadId=u)
    code("NoSuchUpload", a.list_parts, Bucket=B, Key="hand", UploadId=u)
@test
def names():
    for k in ("a b", "a+b", "é/ü", "日本/語", "a%20b", "q?x=1&y", "#h", "a'b\"c", "x/(y)[z]{w}", "tab\tx", "~-_.!*", "=;:@$,"):
        a.put_object(Bucket=B, Key="n/" + k, Body=k.encode()); assert get(b, "n/" + k) == k.encode(), k
        assert [o["Key"] for o in b.list_objects_v2(Bucket=B, Prefix="n/" + k)["Contents"]] == ["n/" + k], k
        b.copy_object(Bucket=B, Key="nn/" + k, CopySource={"Bucket": B, "Key": "n/" + k}); assert get(a, "nn/" + k) == k.encode(), k
        u = a.generate_presigned_url("get_object", Params={"Bucket": B, "Key": "n/" + k}); assert urllib.request.urlopen(u).read() == k.encode()
    r = a.delete_objects(Bucket=B, Delete={"Objects": [{"Key": o["Key"]} for o in a.list_objects_v2(Bucket=B, Prefix="n")["Contents"]]})
    assert len(r["Deleted"]) == 24 and not r.get("Errors"), r
@test
def listing():
    ks = [f"l/{i:04}/{j}" for i in range(60) for j in range(3)]
    with ThreadPoolExecutor(20) as x: list(x.map(lambda k: a.put_object(Bucket=B, Key=k, Body=b""), ks))
    for v in ("list_objects", "list_objects_v2"):
        got = [o["Key"] for p in b.get_paginator(v).paginate(Bucket=B, Prefix="l/", PaginationConfig={"PageSize": 7}) for o in p["Contents"]]; assert got == ks
        got = [o["Prefix"] for p in b.get_paginator(v).paginate(Bucket=B, Prefix="l/", Delimiter="/", PaginationConfig={"PageSize": 7}) for o in p["CommonPrefixes"]]; assert len(got) == 60
    assert b.list_objects_v2(Bucket=B, Prefix="l/", StartAfter="l/0058/2")["KeyCount"] == 3
@test
def conditions():
    e = a.put_object(Bucket=B, Key="c", Body=b"1")["ETag"]
    code("304", b.head_object, Bucket=B, Key="c", IfNoneMatch=e); code("PreconditionFailed", b.get_object, Bucket=B, Key="c", IfMatch='"x"')
    code("PreconditionFailed", b.put_object, Bucket=B, Key="c", Body=b"2", IfNoneMatch="*")
    code("PreconditionFailed", b.put_object, Bucket=B, Key="c", Body=b"2", IfMatch='"x"'); b.put_object(Bucket=B, Key="c", Body=b"2", IfMatch=e)
    won = []
    def go(i):
        try: (a, b)[i % 2].put_object(Bucket=B, Key="race", Body=str(i).encode(), IfNoneMatch="*"); won.append(i)
        except ClientError as x: assert x.response["Error"]["Code"] in ("PreconditionFailed", "ConditionalRequestConflict"), x
    with ThreadPoolExecutor(16) as x: list(x.map(go, range(32)))
    assert len(won) == 1 and get(a, "race") == str(won[0]).encode(), won
@test
def ranges():
    d = os.urandom(3 << 20); a.put_object(Bucket=B, Key="r", Body=d)
    for r, w in (("0-0", d[:1]), ("1048570-1048590", d[1048570:1048591]), ("-17", d[-17:]), ("3000000-", d[3000000:]), ("5-99999999", d[5:])): assert get(b, "r", Range="bytes=" + r) == w, r
    code("InvalidRange", b.get_object, Bucket=B, Key="r", Range="bytes=99999999-")
@test
def presigned():
    u = a.generate_presigned_url("put_object", Params={"Bucket": B, "Key": "p", "ContentType": "text/x"})
    urllib.request.urlopen(urllib.request.Request(u, b"hello", {"Content-Type": "text/x"}, method="PUT")); assert get(b, "p") == b"hello"
    u = a.generate_presigned_url("get_object", Params={"Bucket": B, "Key": "p", "ResponseContentDisposition": "attachment; filename=x"}, ExpiresIn=2)
    assert urllib.request.urlopen(u).headers["Content-Disposition"] == "attachment; filename=x"; time.sleep(4)
    try: urllib.request.urlopen(u); assert False
    except urllib.error.HTTPError as e: assert e.code == 403
@test
def versions_and_locks():
    L = B + "-lock"; a.create_bucket(Bucket=L, ObjectLockEnabledForBucket=True)
    assert b.get_bucket_versioning(Bucket=L)["Status"] == "Enabled"
    v = a.put_object(Bucket=L, Key="k", Body=b"1")["VersionId"]; a.put_object(Bucket=L, Key="k", Body=b"2")
    a.put_object_legal_hold(Bucket=L, Key="k", VersionId=v, LegalHold={"Status": "ON"})
    assert b.get_object_legal_hold(Bucket=L, Key="k", VersionId=v)["LegalHold"]["Status"] == "ON"
    code("AccessDenied", b.delete_object, Bucket=L, Key="k", VersionId=v)
    a.put_object_legal_hold(Bucket=L, Key="k", VersionId=v, LegalHold={"Status": "OFF"})
    b.delete_object(Bucket=L, Key="k"); code("NoSuchKey", a.get_object, Bucket=L, Key="k")
    s = boto3.resource("s3", endpoint_url=os.environ["A"], aws_access_key_id=os.environ["KEY"], aws_secret_access_key=os.environ["SECRET"], region_name="us-east-1").Bucket(L)
    s.object_versions.delete(); s.delete()
@test
def many_at_once():
    d = [os.urandom(70000) for _ in range(40)]
    def go(i):
        c = (a, b)[i % 2]; c.put_object(Bucket=B, Key=f"m/{i}", Body=d[i % 40]); return get((b, a)[i % 2], f"m/{i}") == d[i % 40]
    with ThreadPoolExecutor(32) as x: assert all(x.map(go, range(1500)))
@test
def errors():
    code("NoSuchKey", a.get_object, Bucket=B, Key="nothing"); code("404", a.head_object, Bucket=B, Key="nothing")
    code("NoSuchBucket", a.list_objects_v2, Bucket="not-there-at-all"); code("BucketNotEmpty", a.delete_bucket, Bucket=B)
    a.delete_object(Bucket=B, Key="nothing")
    w = boto3.client("s3", endpoint_url=os.environ["A"], aws_access_key_id=os.environ["KEY"], aws_secret_access_key="wrong", region_name="us-east-1")
    code("SignatureDoesNotMatch", w.list_buckets)
    for m, k in (("PUT", "unsigned"), ("GET", "c"), ("DELETE", "c")):
        try: urllib.request.urlopen(urllib.request.Request(f"{os.environ['A']}/{B}/{k}", b"x" if m == "PUT" else None, method=m)); assert False, m
        except urllib.error.HTTPError as e: assert e.code == 403, m
@test
def asked_for_first():
    for f, want in ((a.get_bucket_cors, "NoSuchCORSConfiguration"), (a.get_bucket_tagging, "NoSuchTagSet"), (a.get_public_access_block, "NoSuchPublicAccessBlockConfiguration"),
                    (a.get_bucket_encryption, "ServerSideEncryptionConfigurationNotFoundError"), (a.get_bucket_lifecycle_configuration, "NoSuchLifecycleConfiguration"), (a.get_bucket_policy, "NoSuchBucketPolicy")):
        code(want, f, Bucket=B)
    assert B in [x["Name"] for p in b.get_paginator("list_buckets").paginate(PaginationConfig={"PageSize": 1}) for x in p["Buckets"]]

print("boto3", boto3.__version__)
a.create_bucket(Bucket=B)
for t in tests:
    try: t(); print("ok", t.__name__, flush=True)
    except Exception as e: fails += 1; print("FAIL", t.__name__, repr(e), traceback.format_exc().splitlines()[-3:-1], flush=True)
r = boto3.resource("s3", endpoint_url=os.environ["A"], aws_access_key_id=os.environ["KEY"], aws_secret_access_key=os.environ["SECRET"], region_name="us-east-1").Bucket(B)
r.objects.all().delete(); r.delete()
print(fails, "failed"); sys.exit(fails > 0)
