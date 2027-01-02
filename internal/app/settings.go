package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/paularlott/cli"
)

// A setting is one of the configuration that can also be given by a flag or in
// the environment: master.flush_every is --master-flush-every and
// SENNIT_MASTER_FLUSH_EVERY.
type setting struct {
	path    string // in the configuration file
	section string // the first part of it, "" for none
	field   reflect.StructField
	index   []int // of the field in its section, or in Config
	within  []int // of the section in Config
}

func (s setting) flag() string { return strings.NewReplacer(".", "-", "_", "-").Replace(s.path) }
func (s setting) env() string {
	return "SENNIT_" + strings.ToUpper(strings.ReplaceAll(s.path, ".", "_"))
}

// envOnly are secrets that can be given in the environment, which others can't
// see, but not by a flag. Those are files, and have a setting of their own.
var envOnly []setting

var settings = func() (l []setting) {
	walk := func(t reflect.Type, section string, within []int) {
		for f := range t.Fields() {
			if f.Tag.Get("usage") == "" && f.Tag.Get("env") == "" {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
			if section != "" {
				name = section + "." + name
			}
			if f.Tag.Get("env") != "" {
				envOnly = append(envOnly, setting{name, section, f, f.Index, within})
				continue
			}
			l = append(l, setting{name, section, f, f.Index, within})
		}
	}
	t := reflect.TypeFor[Config]()
	walk(t, "", nil)
	for f := range t.Fields() {
		if f.Type.Kind() == reflect.Pointer && f.Type.Elem().Kind() == reflect.Struct {
			name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
			walk(f.Type.Elem(), name, f.Index)
		}
	}
	return l
}()

// connect is what reaching a cluster takes.
var connect = []string{"masters", "key_file", "cluster_key_file", "log_level"}

// RunFlags has a flag for every setting.
func RunFlags() []cli.Flag { return flags(func(setting) bool { return true }) }

// ConnectFlags has those for reaching a cluster.
func ConnectFlags() []cli.Flag {
	l := flags(func(s setting) bool { return slices.Contains(connect, s.path) })
	for _, f := range l { // what they say in a server's configuration is more than is wanted here
		switch f := f.(type) {
		case *cli.FlagTyped[string]:
			switch f.Name {
			case "key-file":
				f.Usage = "file with a key for the role admin, or a user's token"
			case "cluster-key-file":
				f.Usage = "file with the cluster key, instead of --key-file"
			}
		case *cli.FlagTyped[[]string]:
			f.Usage = "masters of the cluster, as name=host:port"
		}
	}
	return l
}

func flags(want func(setting) bool) (l []cli.Flag) {
	for _, s := range settings {
		if want(s) {
			l = append(l, s.make())
		}
	}
	return l
}

// The library isn't told the file, only what to call the settings in it: Load
// reads it, and refuses what it doesn't know.
func makeFlag[T any](s setting) cli.Flag {
	return &cli.FlagTyped[T]{Name: s.flag(), Usage: s.field.Tag.Get("usage"), DefaultText: s.field.Tag.Get("default"),
		EnvVars: []string{s.env()}, ConfigPath: []string{s.path}}
}

func (s setting) make() cli.Flag {
	switch reflect.Zero(s.field.Type).Interface().(type) {
	case string:
		return makeFlag[string](s)
	case []string:
		return makeFlag[[]string](s)
	case int:
		return makeFlag[int](s)
	case bool, *bool:
		return makeFlag[bool](s)
	case Duration, *Duration:
		return makeFlag[time.Duration](s)
	}
	panic("no flag for the type of " + s.path)
}

// value is what the flag or the environment has.
func (s setting) value(cmd *cli.Command) (any, error) {
	path := func(p string) (string, error) {
		if p == "" || s.field.Tag.Get("path") == "" {
			return p, nil
		}
		return filepath.Abs(p) // and not relative to the configuration
	}
	switch reflect.Zero(s.field.Type).Interface().(type) {
	case string:
		return path(cmd.GetString(s.flag()))
	case []string:
		l := slices.Clone(cmd.GetStringSlice(s.flag()))
		for i := range l {
			var err error
			if l[i], err = path(l[i]); err != nil {
				return nil, err
			}
		}
		return l, nil
	case int:
		return cmd.GetInt(s.flag()), nil
	case bool:
		return cmd.GetBool(s.flag()), nil
	case *bool:
		b := cmd.GetBool(s.flag())
		return &b, nil
	case Duration:
		return Duration(cmd.GetDuration(s.flag())), nil
	default:
		d := Duration(cmd.GetDuration(s.flag()))
		return &d, nil
	}
}

// places are where a configuration is looked for that isn't named, in this order.
var places = []string{"sennit.toml", "/etc/sennitfs/sennit.toml"}

// find returns the first of the places with a configuration, "" if none has. One
// that may not be looked at counts as there: reading it says why it can't be.
func find() string {
	for _, p := range places {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			return p
		}
	}
	return ""
}

// LoadFor is Load for a command that has some of the settings as flags: a flag
// goes before the environment, and that before the file. Without the name of a file
// the masters and a key have to be given, or else it is looked for.
func LoadFor(cmd *cli.Command, file string) (*Config, error) {
	c := &Config{}
	if file == "" && cmd.FlagSource("masters") == cli.SourceNone {
		if file = find(); file == "" {
			return nil, fmt.Errorf("no configuration: there is no %s. Give --config FILE or set SENNIT_CONFIG", strings.Join(places, " here and no "))
		}
	}
	if file != "" {
		var err error
		if c, err = read(file); err != nil {
			return nil, err
		}
	}
	given := map[string]int{} // how, for the two kinds of key
	for _, s := range settings {
		from := cmd.FlagSource(s.flag())
		if from != cli.SourceEnv && from != cli.SourceCommandLine {
			continue
		}
		in := reflect.ValueOf(c).Elem()
		if s.section != "" {
			if in = in.FieldByIndex(s.within); in.IsNil() {
				if from == cli.SourceCommandLine {
					return nil, fmt.Errorf("--%s: the configuration has no [%s] section", s.flag(), s.section)
				}
				continue // the environment may be for other processes too
			}
			in = in.Elem()
		}
		v, err := s.value(cmd)
		if err != nil {
			return nil, fmt.Errorf("--%s: %w", s.flag(), err)
		}
		if from == cli.SourceEnv && v == "" {
			continue
		}
		in.FieldByIndex(s.index).Set(reflect.ValueOf(v))
		// The file may have the secret itself, which would go before.
		switch s.path {
		case "cluster_key_file":
			c.ClusterKey = ""
			fallthrough
		case "key_file":
			given[s.path] = 1
			if from == cli.SourceCommandLine {
				given[s.path] = 2
			}
		case "ui.password_file":
			c.UI.Password = ""
		}
	}
	for _, s := range envOnly {
		in := reflect.ValueOf(c).Elem().FieldByIndex(s.within)
		if in.IsNil() {
			continue
		}
		// Its file goes before it in the same place, as for a key.
		var file cli.FlagSource
		for _, f := range settings {
			if f.path == s.path+"_file" {
				file = cmd.FlagSource(f.flag())
			}
		}
		v, to := os.Getenv(s.env()), in.Elem().FieldByIndex(s.index)
		switch {
		case file == cli.SourceCommandLine:
			to.SetString("")
		case v != "":
			to.SetString(v)
		case file == cli.SourceEnv:
			to.SetString("")
		}
	}
	// One kind of key goes before the other as well.
	if own, all := given["key_file"], given["cluster_key_file"]; own > all {
		c.ClusterKey, c.ClusterKeyFile = "", ""
	} else if all > own {
		c.KeyFile = ""
	}
	return c, c.check()
}

// WithoutSettings is an environment without any of them.
func WithoutSettings(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(e string) bool {
		name, _, _ := strings.Cut(e, "=")
		return slices.ContainsFunc(append(slices.Clone(envOnly), settings...), func(s setting) bool { return s.env() == name })
	})
}
