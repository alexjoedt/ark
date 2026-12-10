module github.com/alexjoedt/ark

go 1.27.4

require (
	github.com/kevinburke/ssh_config v1.6.0
	github.com/klauspost/compress v1.20.5
	github.com/pkg/sftp v1.13.13
	go.yaml.in/yaml/v3 v3.0.6
	go.yaml.in/yaml/v4 v4.0.0
	golang.org/x/crypto v0.59.0
	golang.org/x/sys v0.50.0
)

require (
	github.com/davecgh/go-spew v1.1.2-0.20180830191138-d8f796af33cc // indirect
	github.com/kr/fs v0.1.0 // indirect
	github.com/pmezard/go-difflib v1.0.1-0.20181226105442-5d4384ee4fb2 // indirect
)

// Published before the on-disk format had settled. They write an earlier
// format; v0.5.0 and later builds refuse their repositories, so v1.0.0 and
// v1.0.1 must not be used.
retract [v1.0.0, v1.0.1]
