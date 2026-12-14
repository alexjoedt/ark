package arkprofile_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkprofile"
)

const fullProfile = `repo: /srv/ark
password-file: /etc/ark/docs.pw
lock-wait: 30s
concurrency: 4
docker-host: unix:///run/docker.sock
backup:
  path: /home/me/Documents
  tag: [docs, daily]
  exclude: ["*.tmp"]
  exclude-file: [/etc/ark/docs.exclude]
  exclude-cloud-files: true
  host: laptop
  comment: nightly
  source: documents
  run-before: mount /mnt/docs
  run-finally: umount /mnt/docs
forget:
  keep-last: 3
  keep-daily: 7
  keep-yearly: unlimited
  keep-within: 30d
  keep-within-hourly: 48h
  keep-within-daily: 14d
  keep-within-weekly: 2m
  keep-within-monthly: 1y
  keep-within-yearly: 10y
  keep-tag: [pinned, "db, prod", ""]
  prune: true
  run-after-fail: echo failed
`

func TestDecodeFillsEveryField(t *testing.T) {
	var p arkprofile.Profile
	if err := arkprofile.Decode(strings.NewReader(fullProfile), &p, ""); err != nil {
		t.Fatal(err)
	}
	want := arkprofile.Profile{
		Repo:         "/srv/ark",
		PasswordFile: "/etc/ark/docs.pw",
		LockWait:     30 * time.Second,
		Concurrency:  4,
		DockerHost:   "unix:///run/docker.sock",
		Backup: arkprofile.Backup{
			Path:              "/home/me/Documents",
			Tags:              []string{"docs", "daily"},
			Excludes:          []string{"*.tmp"},
			ExcludeFiles:      []string{"/etc/ark/docs.exclude"},
			ExcludeCloudFiles: true,
			Host:              "laptop",
			Comment:           "nightly",
			Source:            "documents",
			Hooks:             arkprofile.Hooks{RunBefore: "mount /mnt/docs", RunFinally: "umount /mnt/docs"},
		},
		Forget: arkprofile.Forget{
			KeepLast:   3,
			KeepDaily:  7,
			KeepYearly: ark.Unlimited,
			KeepWithin: ark.Within{Days: 30},

			KeepWithinHourly:  ark.Within{Hours: 48},
			KeepWithinDaily:   ark.Within{Days: 14},
			KeepWithinWeekly:  ark.Within{Months: 2},
			KeepWithinMonthly: ark.Within{Years: 1},
			KeepWithinYearly:  ark.Within{Years: 10},

			KeepTags: []string{"pinned", "db, prod", ""},
			Prune:    true,
			Hooks:    arkprofile.Hooks{RunAfterFail: "echo failed"},
		},
	}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("decoded\n%+v\nwant\n%+v", p, want)
	}
}

// A keep count reads text, and still takes every integer YAML writes.
func TestDecodeReadsAKeepCountInAnyYAMLIntegerForm(t *testing.T) {
	in := "forget:\n  keep-last: 0x10\n  keep-daily: 0o7\n  keep-weekly: 1_000\n  keep-monthly: \"7\"\n  keep-yearly: Unlimited\n"
	var p arkprofile.Profile
	if err := arkprofile.Decode(strings.NewReader(in), &p, ""); err != nil {
		t.Fatal(err)
	}
	want := arkprofile.Forget{KeepLast: 16, KeepDaily: 7, KeepWeekly: 1000, KeepMonthly: 7, KeepYearly: ark.Unlimited}
	if !reflect.DeepEqual(p.Forget, want) {
		t.Errorf("forget = %+v, want %+v", p.Forget, want)
	}
}

// An empty keep-within, as a variable without a value leaves it, is no rule.
func TestDecodeReadsAnEmptyKeepWithinAsNoRule(t *testing.T) {
	for _, in := range []string{"forget:\n  keep-within: \"\"\n", "forget:\n  keep-within:\n"} {
		var p arkprofile.Profile
		err := arkprofile.Decode(strings.NewReader(in), &p, "")
		if err != nil || p.Forget.KeepWithin != (ark.Within{}) {
			t.Errorf("%q: keep-within = %+v, %v, want no window", in, p.Forget.KeepWithin, err)
		}
	}
}

func TestDecodeIntoAStructEmbeddingAProfile(t *testing.T) {
	var s struct {
		arkprofile.Profile `yaml:",inline"`

		Schedule string `yaml:"schedule"`
	}
	in := "repo: /srv/ark\nschedule: daily 03:00\nbackup:\n  path: /data\n"
	if err := arkprofile.Decode(strings.NewReader(in), &s, ""); err != nil {
		t.Fatal(err)
	}
	if s.Schedule != "daily 03:00" || s.Repo != "/srv/ark" || s.Backup.Path != "/data" {
		t.Fatalf("decoded %+v", s)
	}

	err := arkprofile.Decode(strings.NewReader("schedule: daily\nschedul: x\n"), &s, "")
	if err == nil || err.Error() != "line 2: schedul: unknown field" {
		t.Fatalf("unknown key next to schedule: %v", err)
	}
}

func TestDecodeMergesSharedHooks(t *testing.T) {
	in := `backup:
  path: /data
  <<: &hooks
    run-before: mount /data
    run-after: umount /data
forget:
  <<: [*hooks, {run-finally: sync}]
  run-after: echo done
`
	var p arkprofile.Profile
	if err := arkprofile.Decode(strings.NewReader(in), &p, ""); err != nil {
		t.Fatal(err)
	}
	want := arkprofile.Hooks{RunBefore: "mount /data", RunAfter: "echo done", RunFinally: "sync"}
	if p.Backup.RunBefore != "mount /data" || p.Backup.RunAfter != "umount /data" || p.Forget.Hooks != want {
		t.Fatalf("backup hooks %+v, forget hooks %+v", p.Backup.Hooks, p.Forget.Hooks)
	}
}

func TestDecodeRefusesAStructThatCannotHoldAProfile(t *testing.T) {
	var shared struct {
		arkprofile.Profile `yaml:",inline"`

		Repo string `yaml:"repo"`
	}
	if err := arkprofile.Decode(strings.NewReader("repo: x\n"), &shared, ""); err == nil ||
		errors.Is(err, arkprofile.ErrInvalid) {
		t.Errorf("key shared with the profile: %v", err)
	}

	var pointer struct {
		*arkprofile.Profile `yaml:",inline"`
	}
	if err := arkprofile.Decode(strings.NewReader("repo: x\n"), &pointer, ""); err == nil ||
		errors.Is(err, arkprofile.ErrInvalid) {
		t.Errorf("inline *Profile: %v", err)
	}
}

func TestDecodeRejects(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"unknown key", "repo: /r\nrepos: /r\n", "line 2: repos: unknown field"},
		{"unknown key in a section", "backup:\n  path: /p\n  pahts: [/q]\n", "line 3: backup.pahts: unknown field"},
		{"unknown section", "prune:\n  keep-last: 1\n", "line 1: prune: unknown field"},
		{"name is not a key", "name: docs\n", "line 1: name: unknown field"},
		{"backup.name is not a key", "backup:\n  name: docs\n", "line 2: backup.name: unknown field"},
		{"duplicate key", "repo: /a\nrepo: /b\n", "line 2: repo: already defined at line 1"},
		{
			"duplicate key in a section",
			"forget:\n  keep-last: 1\n  keep-last: 2\n",
			"line 3: forget.keep-last: already defined at line 2",
		},
		{"duplicate section", "backup: {}\nbackup: {}\n", "line 2: backup: already defined at line 1"},
		{
			"password",
			"repo: /r\npassword: hunter2\n",
			"line 2: password: a profile holds no password, name a file with password-file or a variable with password-env",
		},
		{"second document", "repo: /a\n---\nrepo: /b\n", "line 2: a second YAML document, a profile is one document"},
		{"empty", "", "empty profile"},
		{"only a comment", "# nothing\n", "empty profile"},
		{"null document", "~\n", "empty profile"},
		{"not a mapping", "- repo\n", "line 1: profile: want a mapping of keys"},
		{"section not a mapping", "backup: /data\n", "line 1: backup: want a mapping of keys"},
		{
			"volume and path",
			"backup:\n  path: /p\n  volume: v\n",
			"line 3: backup.volume: excludes backup.path at line 2",
		},
		{
			"volume and a later source",
			"backup:\n  volume: v\n  source: s\n",
			"line 2: backup.volume: excludes backup.source at line 3",
		},
		{
			"volume and an exclude",
			"backup:\n  volume: v\n  exclude: ['*.tmp']\n",
			"line 2: backup.volume: excludes backup.exclude at line 3",
		},
		{
			"volume and a merged exclude-file",
			"backup:\n  volume: v\n  <<: {exclude-file: [x]}\n",
			"line 2: backup.volume: excludes backup.exclude-file at line 3",
		},
		{
			"no-stop beside a path",
			"backup:\n  path: /p\n  no-stop: true\n",
			"line 3: backup.no-stop: excludes backup.path at line 2",
		},
		{
			"stop-timeout beside a source",
			"backup:\n  source: s\n  stop-timeout: 1m\n",
			"line 3: backup.stop-timeout: excludes backup.source at line 2",
		},
		{"wrong kind", "concurrency: three\n", "line 1: concurrency: want a whole number"},
		{"zero concurrency", "concurrency: 0\n", "line 1: concurrency: 0: want 1 or more"},
		{"negative concurrency", "concurrency: -3\n", "line 1: concurrency: -3: want 1 or more"},
		{
			"unknown repo query parameter",
			"repo: sftp://host/srv/ark?identty=/k\n",
			`line 1: repo: arkuri: sftp:// unknown query parameter "identty"`,
		},
		{
			"unknown repo scheme",
			"repo: ftp://host/srv/ark\n",
			`line 1: repo: arkuri: unsupported scheme "ftp", write /path, local:///path or sftp://[user@]host[:port]/path, or start with s3:`,
		},
		{
			"keep count not a number",
			"forget:\n  keep-last: three\n",
			`line 2: forget.keep-last: "three" is not a whole number or unlimited`,
		},
		{
			"negative keep count",
			"forget:\n  keep-yearly: -1\n",
			"line 2: forget.keep-yearly: negative count -1: write unlimited to keep all",
		},
		{
			"keep-within not a duration",
			"forget:\n  keep-within: 30x\n",
			`line 2: forget.keep-within: "30x" is not a duration: write whole numbers of y (years), m (months), ` +
				"d (days) and h (hours) in that order, as in 30d, 72h or 1y6m",
		},
		{
			"keep-within in minutes",
			"forget:\n  keep-within: 90m\n",
			`line 2: forget.keep-within: "90m": m counts months, up to 11, there are no minutes: write whole ` +
				"numbers of y (years), m (months), d (days) and h (hours) in that order, as in 30d, 72h or 1y6m",
		},
		{
			"keep-within as a Go duration",
			"forget:\n  keep-within: 1h30m\n",
			`line 2: forget.keep-within: "1h30m" is not a duration: write whole numbers of y (years), m (months), ` +
				"d (days) and h (hours) in that order, as in 30d, 72h or 1y6m",
		},
		{
			"keep-within-daily in minutes",
			"forget:\n  keep-within-daily: 90m\n",
			`line 2: forget.keep-within-daily: "90m": m counts months, up to 11, there are no minutes: write whole ` +
				`numbers of y (years), m (months), d (days) and h (hours) in that order, as in 30d, 72h or 1y6m`,
		},
		{
			"zero keep-within",
			"forget:\n  keep-within: 0d\n",
			`line 2: forget.keep-within: duration "0d" is zero: write whole numbers of y (years), m (months), ` +
				"d (days) and h (hours) in that order, as in 30d, 72h or 1y6m",
		},
		{"scalar for a list", "backup:\n  tag: docs\n", "line 2: backup.tag: want a list of strings"},
		{"bare number as duration", "lock-wait: 30\n", "line 1: lock-wait: want a duration such as 30s or 5m"},
		{"bad bool", "insecure-no-password: maybe\n", "line 1: insecure-no-password: want true or false"},
		{"fraction for a whole number", "concurrency: 1.5\n", "line 1: concurrency: want a whole number"},
		{"fraction in a section", "forget:\n  keep-daily: 7.5\n", "line 2: forget.keep-daily: want a whole number"},
		{"complex key", "? [a]\n: 1\n", "line 1: profile: a key must be a plain name, not a list or a mapping"},
		{
			"merge of a scalar",
			"forget:\n  <<: x\n",
			"line 2: forget.<<: want a mapping or a list of mappings to merge",
		},
		{
			"unknown key through a merge",
			"backup: &b\n  path: /p\nforget:\n  <<: *b\n",
			"line 2: forget.path: unknown field",
		},
		{"syntax", "repo: [\n", "line 1: did not find expected node content"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p arkprofile.Profile
			err := arkprofile.Decode(strings.NewReader(tt.in), &p, "")
			if err == nil {
				t.Fatalf("decoded %+v", p)
			}
			if !errors.Is(err, arkprofile.ErrInvalid) {
				t.Errorf("%v does not match ErrInvalid", err)
			}
			if err.Error() != tt.want {
				t.Errorf("got  %q\nwant %q", err, tt.want)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	ok := arkprofile.Profile{Name: "docs", Repo: "/srv/ark", PasswordEnv: "DOCS_PW"}
	ok.Backup.Path = "/data"
	ok.Forget.KeepWithin = ark.Within{Days: 30}
	ok.Forget.KeepWithinWeekly = ark.Within{Months: 2}
	ok.Forget.KeepYearly = ark.Unlimited
	ok.Forget.KeepTags = []string{"pinned", "db, prod", ""}
	if err := ok.Validate(); err != nil {
		t.Fatalf("profile built in code: %v", err)
	}

	tests := []struct {
		name string
		edit func(*arkprofile.Profile)
	}{
		{"file and env", func(p *arkprofile.Profile) { p.PasswordFile = "/pw" }},
		{"insecure and env", func(p *arkprofile.Profile) { p.InsecureNoPassword = true }},
		{"insecure and file", func(p *arkprofile.Profile) {
			p.PasswordEnv, p.PasswordFile, p.InsecureNoPassword = "", "/pw", true
		}},
		{"no name", func(p *arkprofile.Profile) { p.Name = "" }},
		{"upper case", func(p *arkprofile.Profile) { p.Name = "Docs" }},
		{"leading dot", func(p *arkprofile.Profile) { p.Name = ".docs" }},
		{"slash", func(p *arkprofile.Profile) { p.Name = "a/b" }},
		{"negative concurrency", func(p *arkprofile.Profile) { p.Concurrency = -4 }},
		{"negative lock-wait", func(p *arkprofile.Profile) { p.LockWait = -time.Second }},
		{"negative stop-timeout", func(p *arkprofile.Profile) { p.Backup.StopTimeout = -time.Second }},
		{"no-stop beside a path", func(p *arkprofile.Profile) { p.Backup.NoStop = true }},
		{"negative keep-daily", func(p *arkprofile.Profile) { p.Forget.KeepDaily = -2 }},
		{"negative keep-yearly", func(p *arkprofile.Profile) { p.Forget.KeepYearly = -7 }},
		{"negative keep-within", func(p *arkprofile.Profile) { p.Forget.KeepWithin = ark.Within{Days: -1} }},
		{"keep-within of 90 months", func(p *arkprofile.Profile) { p.Forget.KeepWithin = ark.Within{Months: 90} }},
		{"keep-within-hourly", func(p *arkprofile.Profile) { p.Forget.KeepWithinHourly = ark.Within{Hours: -1} }},
		{"keep-within-daily", func(p *arkprofile.Profile) { p.Forget.KeepWithinDaily = ark.Within{Days: -1} }},
		{"keep-within-weekly", func(p *arkprofile.Profile) { p.Forget.KeepWithinWeekly = ark.Within{Months: 90} }},
		{"keep-within-monthly", func(p *arkprofile.Profile) { p.Forget.KeepWithinMonthly = ark.Within{Years: -1} }},
		{"keep-within-yearly", func(p *arkprofile.Profile) { p.Forget.KeepWithinYearly = ark.Within{Years: -1} }},
		{"keep-tag trailing comma", func(p *arkprofile.Profile) { p.Forget.KeepTags = []string{"", "pinned,"} }},
		{"keep-tag doubled comma", func(p *arkprofile.Profile) { p.Forget.KeepTags = []string{"db,,prod"} }},
		{"keep-tag only commas", func(p *arkprofile.Profile) { p.Forget.KeepTags = []string{" , "} }},
		{"empty backup tag", func(p *arkprofile.Profile) { p.Backup.Tags = []string{"db", ""} }},
		{"bad label key", func(p *arkprofile.Profile) { p.Backup.Labels = map[string]string{"-app": "x"} }},
		{"reserved label", func(p *arkprofile.Profile) { p.Backup.Labels = map[string]string{"ark/path": "/x"} }},
		{"volume and backup.path", func(p *arkprofile.Profile) { p.Backup.Volume = "v" }},
		{"volume and backup.exclude", func(p *arkprofile.Profile) {
			p.Backup.Path, p.Backup.Volume, p.Backup.Excludes = "", "v", []string{"*.tmp"}
		}},
		{"volume and backup.exclude-file", func(p *arkprofile.Profile) {
			p.Backup.Path, p.Backup.Volume, p.Backup.ExcludeFiles = "", "v", []string{"/x"}
		}},
		{"volume and backup.exclude-cloud-files", func(p *arkprofile.Profile) {
			p.Backup.Path, p.Backup.Volume, p.Backup.ExcludeCloudFiles = "", "v", true
		}},
		{"volume and backup.source", func(p *arkprofile.Profile) {
			p.Backup.Path, p.Backup.Volume, p.Backup.Source = "", "v", "s"
		}},
		{"remote docker-host without backup.host", func(p *arkprofile.Profile) {
			p.Backup.Path, p.Backup.Volume, p.DockerHost = "", "v", "tcp://db1:2376"
		}},
		{"ssh docker-host", func(p *arkprofile.Profile) {
			p.Backup.Path, p.Backup.Volume, p.Backup.Host, p.DockerHost = "", "v", "db1", "ssh://admin@db1"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := ok
			tt.edit(&p)
			err := p.Validate()
			if !errors.Is(err, arkprofile.ErrInvalid) {
				t.Fatalf("Validate = %v, want ErrInvalid", err)
			}
			if key, ok := strings.CutPrefix(tt.name, "negative keep-"); ok &&
				!strings.Contains(err.Error(), "forget.keep-"+key) {
				t.Errorf("Validate = %v, want the key forget.keep-%s named", err, key)
			}
			if key, ok := strings.CutPrefix(tt.name, "volume and "); ok &&
				!strings.Contains(err.Error(), "backup.volume and "+key) {
				t.Errorf("Validate = %v, want backup.volume and %s named", err, key)
			}
			if strings.Contains(tt.name, "without backup.host") && !strings.Contains(err.Error(), "set backup.host") {
				t.Errorf("Validate = %v, want the backup.host fix named", err)
			}
			if tt.name == "ssh docker-host" && !strings.Contains(err.Error(), "ssh://") {
				t.Errorf("Validate = %v, want ssh:// named", err)
			}
			if strings.Contains(tt.name, "label") && !errors.Is(err, ark.ErrInvalidLabel) {
				t.Errorf("Validate = %v, want ark.ErrInvalidLabel too", err)
			}
		})
	}
}

func TestValidateAcceptsVolumeProfiles(t *testing.T) {
	for _, p := range []arkprofile.Profile{
		{Name: "db", Backup: arkprofile.Backup{Volume: "pgdata"}},
		{Name: "db", DockerHost: "unix:///run/docker.sock", Backup: arkprofile.Backup{Volume: "pgdata"}},
		{Name: "db", DockerHost: "npipe:////./pipe/docker_engine", Backup: arkprofile.Backup{Volume: "pgdata"}},
		{Name: "db", DockerHost: "tcp://db1:2375", Backup: arkprofile.Backup{Volume: "pgdata", Host: "db1"}},
		{Name: "db", Backup: arkprofile.Backup{Volume: "pgdata", NoStop: true, StopTimeout: time.Minute}},
		// a profile naming neither may still set how a volume argument stops
		{Name: "db", Backup: arkprofile.Backup{StopTimeout: time.Minute}},
		// docker-host only names the host of a volume backup
		{Name: "db", DockerHost: "tcp://db1:2375", Backup: arkprofile.Backup{Path: "/data"}},
	} {
		if err := p.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v", p, err)
		}
	}
}

// Decode refuses what Validate refuses: a key beside the volume only when it
// is set, so an empty or false one passes both.
func TestDecodeVolumeBesideUnsetKeys(t *testing.T) {
	p := arkprofile.Profile{Name: "db"}
	in := "backup:\n  volume: v\n  path: ''\n  exclude: []\n  exclude-cloud-files: false\n  source: ''\n"
	if err := arkprofile.Decode(strings.NewReader(in), &p, "/etc/ark"); err != nil {
		t.Fatalf("Decode = %v", err)
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
}

func writeFile(t *testing.T, path, data string, perm os.FileMode) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	p, err := arkprofile.Load(writeFile(t, filepath.Join(dir, "docs.v2_a-b.yaml"), "repo: /srv/ark\n", 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "docs.v2_a-b" || p.Repo != "/srv/ark" {
		t.Fatalf("loaded %+v", p)
	}

	tests := []struct {
		name, file, data string
		perm             os.FileMode
		want             string
	}{
		{"group writable", "g.yaml", "repo: /r\n", 0o620, "writable by group or others (mode 0620)"},
		{"others writable", "o.yaml", "repo: /r\n", 0o602, "writable by group or others (mode 0602)"},
		{"bad name", "Docs.yaml", "repo: /r\n", 0o600, `name "Docs"`},
		{
			"decode error names file and line",
			"bad.yaml", "repo: /r\nrepo: /s\n", 0o600,
			"bad.yaml: line 2: repo: already defined",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := arkprofile.Load(writeFile(t, filepath.Join(dir, tt.file), tt.data, tt.perm))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load = %v, want %q", err, tt.want)
			}
		})
	}
}

type ownedBy struct {
	fs.FileInfo
	uid uint32
}

func (o ownedBy) Mode() fs.FileMode { return 0o600 }
func (o ownedBy) Sys() any          { return &syscall.Stat_t{Uid: o.uid} }

func TestCheckFileRefusesAForeignOwner(t *testing.T) {
	me := uint32(os.Getuid())
	if err := arkprofile.CheckFile(ownedBy{uid: me}); err != nil {
		t.Errorf("own file: %v", err)
	}
	if err := arkprofile.CheckFile(ownedBy{uid: 0}); err != nil {
		t.Errorf("root's file: %v", err)
	}
	if err := arkprofile.CheckFile(ownedBy{uid: me + 1}); err == nil {
		t.Error("a file of another user was accepted")
	}
}

func TestCheckPasswordFileAdvisesOnAReadableFile(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		perm    os.FileMode
		wantErr bool
	}{{0o600, false}, {0o640, true}, {0o644, true}, {0o666, true}} {
		path := writeFile(t, filepath.Join(dir, "pw"+strconv.FormatUint(uint64(tc.perm), 8)), "secret\n", tc.perm)
		if err := os.Chmod(path, tc.perm); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := arkprofile.CheckPasswordFile(fi); (got != nil) != tc.wantErr {
			t.Errorf("mode %04o: got %v, want error %v", tc.perm, got, tc.wantErr)
		}
		if pw, err := arkprofile.ReadPasswordFile(path); err != nil || pw != "secret" {
			t.Errorf("mode %04o: ReadPasswordFile = %q, %v", tc.perm, pw, err)
		}
	}
}

func TestPassword(t *testing.T) {
	dir := t.TempDir()
	pwFile := writeFile(t, filepath.Join(dir, "pw"), "secret\r\n", 0o600)
	emptyFile := writeFile(t, filepath.Join(dir, "empty"), "\n", 0o600)
	t.Setenv("ARK_PASSWORD", "from-ark-password")
	t.Setenv("ARK_PASSWORD_FILE", pwFile)
	t.Setenv("DOCS_PW", "from-env")
	t.Setenv("EMPTY_PW", "")

	tests := []struct {
		name    string
		p       arkprofile.Profile
		want    ark.Password
		wantErr string
	}{
		{"file", arkprofile.Profile{PasswordFile: pwFile}, ark.NewPassword("secret"), ""},
		{"env", arkprofile.Profile{PasswordEnv: "DOCS_PW"}, ark.NewPassword("from-env"), ""},
		{"insecure", arkprofile.Profile{InsecureNoPassword: true}, ark.NoPassword(), ""},
		{"empty file", arkprofile.Profile{PasswordFile: emptyFile}, ark.Password{}, "is empty"},
		{
			"unset env",
			arkprofile.Profile{PasswordEnv: "NO_SUCH_PW"},
			ark.Password{},
			"variable NO_SUCH_PW is not set",
		},
		{"empty env", arkprofile.Profile{PasswordEnv: "EMPTY_PW"}, ark.Password{}, "variable EMPTY_PW is not set"},
		{
			"conflict",
			arkprofile.Profile{PasswordEnv: "DOCS_PW", InsecureNoPassword: true},
			ark.Password{},
			"conflicts",
		},
		{"none ignores ARK_ variables", arkprofile.Profile{}, ark.Password{}, arkprofile.ErrNoPassword.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pw, err := tt.p.Password()
			if tt.wantErr == "" {
				if err != nil || pw != tt.want {
					t.Fatalf("Password = %v, %v; want %v", pw, err, tt.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Password error = %v, want %q", err, tt.wantErr)
			}
		})
	}
	if _, err := (&arkprofile.Profile{}).Password(); !errors.Is(err, arkprofile.ErrNoPassword) {
		t.Errorf("no source: %v, want ErrNoPassword", err)
	}
}

func TestPackageDocExampleIsValid(t *testing.T) {
	data, err := os.ReadFile("profile.go")
	if err != nil {
		t.Fatal(err)
	}
	doc, _, _ := strings.Cut(string(data), "\npackage ")
	// Each run of indented lines is one example profile.
	var examples []string
	var b strings.Builder
	for l := range strings.Lines(doc) {
		if s, ok := strings.CutPrefix(l, "//\t"); ok {
			b.WriteString(s)
		} else if b.Len() > 0 {
			examples = append(examples, b.String())
			b.Reset()
		}
	}
	var got []arkprofile.Profile
	for _, ex := range examples {
		p := arkprofile.Profile{Name: "docs"}
		if err := arkprofile.Decode(strings.NewReader(ex), &p, "/etc/ark"); err != nil {
			t.Fatalf("%v in\n%s", err, ex)
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("%v in\n%s", err, ex)
		}
		got = append(got, p)
	}
	if len(got) != 2 || got[0].Forget.RunAfter == "" || got[0].Backup.RunAfterFail == "" ||
		got[1].Backup.Volume == "" || got[1].DockerHost == "" {
		t.Fatalf("examples lost keys: %+v", got)
	}
}

func TestDecodeRefusesAConflictsTagOfNoKey(t *testing.T) {
	var v struct {
		A string `yaml:"a" conflicts:"b"`
	}
	err := arkprofile.Decode(strings.NewReader("a: x\n"), &v, "/etc/ark")
	if err == nil || !strings.Contains(err.Error(), `conflicts with "b", which is no key`) {
		t.Fatalf("Decode = %v, want the stray conflicts tag named", err)
	}
}

func TestDecodeRefusesAnScpFormRepo(t *testing.T) {
	for _, repo := range []string{"nas:/srv/ark", "user@nas:srv/ark"} {
		var p arkprofile.Profile
		err := arkprofile.Decode(strings.NewReader("repo: "+repo+"\n"), &p, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "scp form") ||
			!strings.HasPrefix(err.Error(), "line 1: repo: ") {
			t.Errorf("repo %q: %v, want an scp form error", repo, err)
		}
	}
}
