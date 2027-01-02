package main

import (
	"strings"

	"github.com/paularlott/cli"
)

// examples are shown by --help, by the command they are for. Each has to fit on
// a line of 77 characters, as the help would break it otherwise.
var examples = map[string][]string{
	"mount":                  {"sennit mount --config /etc/sennitfs/mount.toml /mnt", "sennit mount --config /etc/sennitfs/mount.toml --path photos /mnt/photos"},
	"status":                 {"sennit status", "sennit status --check"},
	"bucket create":          {"sennit bucket create photos", "sennit bucket create photos --copies 3 --quota 500GB", "sennit bucket create vms --chunk-size 64KiB"},
	"bucket set":             {"sennit bucket set photos --copies 3", "sennit bucket set photos --archive-copies \"2 hdd\" --archive-after 30d", "sennit bucket set photos --quota none"},
	"bucket delete-versions": {"sennit bucket delete-versions photos --prefix 2019/"},
	"bucket lifecycle":       {"sennit bucket lifecycle logs", "sennit bucket lifecycle logs --rule old --prefix app/ --expire 30d", "sennit bucket lifecycle logs --rule old --remove"},
	"bucket policy":          {"sennit bucket policy photos", "sennit bucket policy photos --set policy.json"},
	"snapshot create":        {"sennit snapshot create photos", "sennit snapshot create photos before-cleanup --keep 30d"},
	"snapshot schedule":      {"sennit snapshot schedule photos hourly=2d daily=30d weekly=12w", "sennit snapshot schedule photos none"},
	"clone":                  {"sennit clone site: site-test:", "sennit clone site:app site:app-new --exclude cache --dry-run"},
	"send":                   {"sennit send photos: photos-copy: --to-config /etc/sennitfs/other.toml", "sennit send photos:2026 archive:2026 --to-config other.toml --keep 90d", "sennit send site: site: --to-config other.toml --chown 33:33"},
	"receive":                {"sennit receive photos-copy: photos: --from-config backup.toml", "sennit receive photos: photos: --from-config other.toml --snapshot latest"},
	"remove":                 {"sennit remove site:releases/2026-11"},
	"promote":                {"sennit promote photos:2019/holiday"},
	"user create":            {"sennit user create anna --s3 photos,music:ro --mount photos", "sennit user create admin --admin --ui write --control"},
	"user access":            {"sennit user access anna --s3 photos,music --ui read"},
	"user secret":            {"sennit user secret anna"},
	"user token":             {"sennit user token anna --out anna.token", "sennit user token anna --revoke"},
	"key create":             {"sennit key create node4 --role chunk --out node4.key", "sennit key create web1 --role mount --bucket site --out web1.key"},
	"key allow":              {"sennit key allow web1 --bucket site --bucket media"},
	"maintenance":            {"sennit maintenance on", "sennit maintenance off"},
	"server drain":           {"sennit server drain node4", "sennit server drain node4 /mnt/disk2"},
	"server tag":             {"sennit server tag node4 dc=syd", "sennit server tag node4 /mnt/disk2 ssd"},
	"server untag":           {"sennit server untag node4 /mnt/disk2 ssd"},
	"master add":             {"sennit master add node2=10.0.0.2:7700"},
	"master backup":          {"sennit master backup /backup/sennit.copy --keep 7", "sennit master backup --chunk-servers"},
	"master promote":         {"sennit master promote", "sennit master promote --config /etc/sennitfs/sennit.toml"},
	"master rescue":          {"sennit master rescue /backup/sennit.copy --config node1.toml", "sennit master rescue --chunk-servers 10.0.0.1:7700,10.0.0.2:7700"},
}

// withExamples puts them under the descriptions.
func withExamples(c *cli.Command, path string) {
	for _, sub := range c.Commands {
		p := strings.TrimSpace(path + " " + sub.Name)
		if l := examples[p]; l != nil {
			sub.Description = strings.TrimSpace(sub.Description + "\n\nExamples:\n\n" + strings.Join(l, "\n\n"))
		}
		withExamples(sub, p)
	}
}
