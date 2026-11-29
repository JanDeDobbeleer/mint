package mint

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/JanDeDobbeleer/mint/internal/environment"
	"github.com/JanDeDobbeleer/mint/internal/vault"
)

const environmentKeyInfo = "mint:environment-approvals:v1"
const imageHelp = `mint image stages and approves Docker-free environment archives.

Usage:
  mint image stage --descriptor PATH --asset SHA256=PATH [--asset SHA256=PATH...] [--password-stdin]
  mint image approve --descriptor PATH [--password-stdin]
  mint image update --previous PATH --descriptor PATH --asset SHA256=PATH [...] [--password-stdin]
  mint image prune --obsolete APPROVAL_ID [--obsolete APPROVAL_ID...] [--password-stdin]

Paths must be absolute. Assets are verified plain tar archives, never host scripts.
Staging does not approve. Explicit approval or update does not certify an MXC image.
Running daemons hold the store lock; pruning cannot remove their assets.
`

type imageValues []string

func (v *imageValues) String() string { return "" }
func (v *imageValues) Set(value string) error {
	if len(*v) >= 128 {
		return errors.New("image option exceeds its item budget")
	}
	*v = append(*v, value)
	return nil
}

var imageDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func runImage(args []string, stdin io.Reader, stdout, stderr io.Writer) (returned error) {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		_, err := io.WriteString(stdout, imageHelp)
		return err
	}
	action := args[0]
	if action != "stage" && action != "approve" && action != "update" && action != "prune" {
		return errors.New("image command must be stage, approve, update or prune")
	}
	flags := flag.NewFlagSet("image", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var descriptorPath, previousPath string
	var assets, obsolete imageValues
	var passwordStdin bool
	flags.StringVar(&descriptorPath, "descriptor", "", "")
	flags.StringVar(&previousPath, "previous", "", "")
	flags.BoolVar(&passwordStdin, "password-stdin", false, "")
	flags.Var(&assets, "asset", "")
	flags.Var(&obsolete, "obsolete", "")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 {
		return errors.New("invalid image options; use mint image --help")
	}
	if (action == "prune" && (descriptorPath != "" || previousPath != "" || len(assets) != 0)) ||
		(action != "prune" && len(obsolete) != 0) || (action != "update" && previousPath != "") ||
		(action == "approve" && len(assets) != 0) {
		return errors.New("image options do not match their operation")
	}
	var descriptor, previous environment.Descriptor
	var err error
	if action != "prune" {
		descriptor, err = readEnvironmentDescriptor(descriptorPath)
		if err != nil {
			return err
		}
	}
	if action == "update" {
		previous, err = readEnvironmentDescriptor(previousPath)
		if err != nil {
			return err
		}
	}
	sources := make(map[string]io.Reader)
	for _, asset := range assets {
		digest, path, ok := strings.Cut(asset, "=")
		if !ok || !imageDigest.MatchString(digest) || !filepath.IsAbs(path) || sources[digest] != nil {
			return errors.New("asset requires a unique SHA256 and absolute archive path")
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("environment asset must be a regular archive")
		}
		file, err := os.Open(path)
		if err != nil {
			return errors.New("cannot open environment asset")
		}
		defer func() { _ = file.Close() }()
		actual, err := file.Stat()
		if err != nil || !os.SameFile(info, actual) {
			return errors.New("environment asset changed while opening")
		}
		sources[digest] = file
	}
	if action == "prune" {
		if len(obsolete) == 0 {
			return errors.New("pruning requires explicit obsolete approval IDs")
		}
		for _, id := range obsolete {
			if !imageDigest.MatchString(id) {
				return errors.New("obsolete approval ID must be lowercase SHA256")
			}
		}
	}
	directory, err := configDirectory()
	if err != nil {
		return err
	}
	var password vault.Prompter = passwordPrompter{terminalPrompter{stdin: stdin, stderr: stderr}}
	if passwordStdin {
		source := vault.NewStdinPrompter(stdin)
		defer source.Close()
		password = source
	}
	v, err := vault.Unlock(directory, password)
	if err != nil {
		return err
	}
	defer v.Close()
	key, err := v.DeriveKey(environmentKeyInfo, 32)
	if err != nil {
		return err
	}
	defer key.Destroy()
	keyBytes := []byte(key.Reveal())
	defer clear(keyBytes)
	store, err := openEnvironmentStore(directory, keyBytes)
	if err != nil {
		return err
	}
	defer func() { returned = errors.Join(returned, store.Close()) }()
	var result any
	switch action {
	case "stage":
		if err := store.Stage(descriptor, sources); err != nil {
			return err
		}
		result = map[string]any{"staged": descriptor.RootfsSHA256, "approved": false}
	case "approve":
		approval, err := store.Approve(descriptor)
		if err != nil {
			return err
		}
		result = map[string]any{"approval": approval, "rootfs": descriptor.RootfsSHA256, "runtime_certified": false}
	case "update":
		approval, err := store.Update(previous, descriptor, sources)
		if err != nil {
			return err
		}
		result = map[string]any{"approval": approval, "rootfs": descriptor.RootfsSHA256, "runtime_certified": false}
	case "prune":
		result, err = store.Prune(obsolete, nil)
		if err != nil {
			return err
		}
	}
	return json.NewEncoder(stdout).Encode(result)
}

func openEnvironmentStore(directory string, key []byte) (*environment.Store, error) {
	path := filepath.Join(directory, "environments")
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, errors.New("cannot initialize environment storage")
	}
	return environment.Open(path, key)
}

func readEnvironmentDescriptor(path string) (environment.Descriptor, error) {
	if !filepath.IsAbs(path) {
		return environment.Descriptor{}, errors.New("environment descriptor path must be absolute")
	}
	data, err := readRunFile(path, 1<<20)
	if err != nil {
		return environment.Descriptor{}, err
	}
	return environment.ParseDescriptor(bytes.NewReader(data))
}
