package adb

import (
	"context"
	// "errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/electricbubble/gadb"
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "adb",
		Description: "Android Debug Bridge",
		NewFs:       NewFs,
		Options: []fs.Option{{
			Name:     "serial",
			Help:     "The device serial to use. Leave empty for auto selection.",
			Advanced: true,
		}, {
			Name:     "host",
			Default:  "localhost",
			Help:     "The ADB server host.",
			Advanced: true,
		}, {
			Name:     "port",
			Default:  5037,
			Help:     "The ADB server port.",
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			Default: (encoder.Standard |
				encoder.EncodeInvalidUtf8 |
				encoder.EncodeWin |
				encoder.EncodeBackSlash),
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	Serial         string
	Host           string
	Port           uint16
	Executable     string
	Enc            encoder.MultiEncoder `config:"encoding"`
}

// Fs represents a adb device
type Fs struct {
	name     string       // name of this remote
	root     string       // the path we are working on
	opt      Options      // parsed options
	features *fs.Features // optional features
	device *execDevice
}

// Object describes a adb file
type Object struct {
	fs     *Fs
	info   *gadb.DeviceFileInfo
	path   string
	remote string
}

type Directory struct {
	Object
}

type execDevice struct {
	*gadb.Device
}

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string {
	return f.name
}

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string {
	return f.root
}

// String converts this Fs to a string
func (f *Fs) String() string {
	return fmt.Sprintf("ADB root '%s'", f.root)
}

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features {
	return f.features
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	opt := new(Options)
	err := configstruct.Set(m, opt)
	if err != nil {
		return nil, err
	}

	if root == "" {
		root = "/"
	}
	root = opt.Enc.ToStandardPath(root)

	f := &Fs{
		name: name,
		root: root,
		opt:  *opt,
	}
	f.features = (&fs.Features{
		CanHaveEmptyDirectories: true,
	}).Fill(ctx, f)

	adbClient, err := gadb.NewClientWith(opt.Host, int(opt.Port))
	if err != nil {
		return nil, fmt.Errorf("failed to connect adb server: %w", err)
	}

	devices, err := adbClient.DeviceList()
	if err != nil {
		return nil, err
	}

	if len(devices) == 0 {
		return nil, fmt.Errorf("list of devices is empty")
	}

	device := devices[0]
	f.device = &execDevice{&device}

	// if root != "/" {
	// 	remote := path.Base(root)
	// 	f.root = path.Dir(root)
	// 	if f.root == "." {
	// 		f.root = "/"
	// 	}
	// 	_, err = f.NewObject(ctx, remote)
	// 	if err != nil {
	// 		if err == fs.ErrorIsDir {
	// 			f.root = root
	// 			return f, nil
	// 		}
	// 		if err == fs.ErrorObjectNotFound || errors.Is(err, fs.ErrorNotAFile) {
	// 			f.root = root
	// 			return f, nil
	// 		}
	// 		return nil, err
	// 	}
	// 	return f, fs.ErrorIsFile
	// }

	return f, nil
}

// Precision of the object storage system
func (f *Fs) Precision() time.Duration {
	return 1 * time.Second
}

// Hashes returns the supported hash sets.
func (f *Fs) Hashes() hash.Set {
	return hash.Set(hash.None)
}

func (f *Fs) toDevicePath(standardPath string) string {
	return f.opt.Enc.FromStandardPath(standardPath)
}

func (f *Fs) toStandardName(deviceName string) string {
	return f.opt.Enc.ToStandardName(deviceName)
}

// List the objects and directories in dir into entries.  The
// entries can be returned in any order but should be for a
// complete directory.
//
// dir should be "" to list the root, and should not have
// trailing slashes.
//
// This should return ErrDirNotFound if the directory isn't
// found.
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	absoluteDir := normalizeRemote(dir, f.root)
	p := f.toDevicePath(absoluteDir)

	_, err = f.findObject(absoluteDir)
	switch err {
	case fs.ErrorObjectNotFound:
		return nil, fs.ErrorDirNotFound
	}

	files, err := f.device.List(p)
	if err != nil {
		return nil, err
	}

	remoteDir := absoluteDir
	if f.root != "/" {
		remoteDir = cleanRemote(absoluteDir)
		root := cleanRemote(f.root)
		if root != "" && strings.HasPrefix(remoteDir, root) {
			remoteDir = strings.TrimPrefix(remoteDir, root)
			remoteDir = strings.TrimPrefix(remoteDir, "/")
		}
	} else if remoteDir == "/" {
		remoteDir = ""
	}

	entries = make(fs.DirEntries, 0, len(files))
	for _, file := range files {
		fi := file
		name := strings.TrimPrefix(fi.Name, "/")
		name = f.toStandardName(name)
		if name == "" || name == "." || name == ".." {
			continue
		}
		fi.Name = name
		remote := path.Join(remoteDir, name)

		if fi.IsDir() {
			entries = append(entries, fs.NewDir(remote, fi.LastModified))
			continue
		}

		entries = append(entries, &Object{
			fs:   f,
			info: &fi,
			path: remoteDir,
		})
	}

	return entries, nil
}

func (f *Fs) findObject(remote string) (*Object, error) {
	remote = normalizeRemote(remote, f.root)
	parent := path.Dir(remote)
	base := path.Base(remote)

	files, err := f.device.List(f.toDevicePath(parent))
	if err != nil {
		return nil, err
	}

	for _, file := range files {
		name := strings.TrimPrefix(file.Name, "/")
		name = f.toStandardName(name)
		if name == "" || name == "." || name == ".." {
			continue
		}
		if name != base {
			continue
		}
		fi := file
		fi.Name = name
		if fi.IsDir() {
			return nil, fs.ErrorIsDir
		}
		relParent := parent
		if f.root != "/" {
			relParent = cleanRemote(parent)
			root := cleanRemote(f.root)
			if root != "" && strings.HasPrefix(relParent, root) {
				relParent = strings.TrimPrefix(relParent, root)
				relParent = strings.TrimPrefix(relParent, "/")
			}
		}
		return &Object{
			fs:   f,
			info: &fi,
			path: relParent,
		}, nil
	}
	return nil, fs.ErrorObjectNotFound
}


func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	remote = normalizeRemote(remote, f.root)
	return f.findObject(remote)
}

func normalizeRemote(src, root string) string {
	if src == "" {
		if strings.HasPrefix(root, "/") {
			return root
		}
		return "/" + root
	}
	if strings.HasPrefix(cleanRemote(src), cleanRemote(root)) {
		if !strings.HasPrefix(src, "/") {
			return "/" + src
		} else {
			return src
		}
	}

	remote := path.Join(root, src)
	if !strings.HasPrefix(remote, "/") {
		return "/" + remote
	} else {
		return remote
	}
}

// Put uploads an object to the remote.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	remote := normalizeRemote(src.Remote(), f.root)
	modTime := src.ModTime(ctx)
	if modTime.IsZero() {
		modTime = time.Now()
	}
	reader := &AdbReader{r: in}
	if err := f.device.Push(reader, f.toDevicePath(remote), modTime); err != nil {
		return nil, err
	}

	obj, err := f.findObject(remote)
	return obj, err
}

// // Mkdir makes the directory (container, bucket)
// //
// // Shouldn't return an error if it already exists
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	fpath := normalizeRemote(dir, f.root)
	// fpath := path.Join(f.root, dir)
	_, err := f.findObject(fpath)
	switch err {
	case nil:
		return fs.ErrorIsFile
	case fs.ErrorIsDir:
		return nil
	case fs.ErrorObjectNotFound:
		// continue
	default:
		return err
	}

	cmd := "mkdir -p " + shellQuote(f.toDevicePath(fpath))
	output, err := f.device.RunShellCommand(cmd)
	if err != nil {
		return err
	}
	if strings.Contains(strings.ToLower(output), "permission denied") {
		return fs.ErrorPermissionDenied
	}

	_, err = f.findObject(fpath)
	switch err {
	case fs.ErrorIsDir:
		return nil
	case nil:
		return fs.ErrorIsFile
	case fs.ErrorObjectNotFound:
		return fmt.Errorf("mkdir failed for %q: %s", fpath, strings.TrimSpace(output))
	default:
		return err
	}
}

// Rmdir removes an empty directory.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	fpath := normalizeRemote(dir, f.root)
	_, err := f.findObject(fpath)
	switch err {
	case nil:
		return fs.ErrorIsFile
	case fs.ErrorObjectNotFound:
		return fs.ErrorDirNotFound
	case fs.ErrorIsDir:
		// continue
	default:
		return err
	}

	entries, err := f.List(ctx, fpath)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fs.ErrorDirectoryNotEmpty
	}

	output, err := f.device.RunShellCommand("rmdir " + shellQuote(f.toDevicePath(fpath)))
	if err != nil {
		return err
	}

	lowerOutput := strings.ToLower(output)
	if strings.Contains(lowerOutput, "permission denied") {
		return fs.ErrorPermissionDenied
	}
	if strings.Contains(lowerOutput, "directory not empty") {
		return fs.ErrorDirectoryNotEmpty
	}
	if strings.Contains(lowerOutput, "no such file") {
		return fs.ErrorDirNotFound
	}

	_, err = f.findObject(fpath)
	switch err {
	case fs.ErrorObjectNotFound:
		return nil
	case fs.ErrorIsDir:
		return fmt.Errorf("rmdir failed for %q: %s", fpath, strings.TrimSpace(output))
	case nil:
		return fs.ErrorIsFile
	default:
		return err
	}
}

// Fs returns the parent Fs.
func (o *Object) Fs() fs.Info {
	return o.fs
}

// Return a string version
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}
	return o.Remote()
}

// Remote returns the remote path
func (o *Object) Remote() string {
	return path.Join(o.path, o.info.Name)
}

// ModTime returns the modification date of the file
func (o *Object) ModTime(ctx context.Context) time.Time {
	return o.info.LastModified
}

// Size returns the size of the file
func (o *Object) Size() int64 {
	return int64(o.info.Size)
}

// Hash returns the selected checksum of the file
// If no checksum is available it returns ""
// Hash returns the selected checksum of the file.
func (o *Object) Hash(ctx context.Context, ty hash.Type) (string, error) {
	return "", hash.ErrUnsupported
}

// Storable says whether this object can be stored
func (o *Object) Storable() bool {
	return true
}

// SetModTime sets the metadata on the object to set the modification date
// SetModTime sets the metadata on the object to set the modification date.
func (o *Object) SetModTime(ctx context.Context, t time.Time) error {
	return fs.ErrorCantSetModTime
}

// Open opens the file for read.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	offset := int64(0)
	limit := int64(-1)
	if len(options) > 0 {
		fs.FixRangeOption(options, o.Size())
		for _, option := range options {
			switch x := option.(type) {
			case *fs.RangeOption:
				offset, limit = x.Decode(o.Size())
			case *fs.SeekOption:
				offset, limit = x.Offset, -1
			default:
				if option.Mandatory() {
					return nil, fs.ErrorNotImplemented
				}
			}
		}
	}
	if offset < 0 {
		offset = 0
	}

	srcReader, srcWriter := io.Pipe()
	go func() {
		p := normalizeRemote(o.Remote(), o.fs.root)
		err := o.fs.device.Pull(o.fs.toDevicePath(p), srcWriter)
		_ = srcWriter.CloseWithError(err)
	}()
	if offset == 0 && limit < 0 {
		return srcReader, nil
	}

	outReader, outWriter := io.Pipe()
	go func() {
		defer func() { _ = srcReader.Close() }()
		if offset > 0 {
			if _, err := io.CopyN(io.Discard, srcReader, offset); err != nil {
				_ = outWriter.CloseWithError(err)
				return
			}
		}
		var err error
		if limit >= 0 {
			_, err = io.CopyN(outWriter, srcReader, limit)
		} else {
			_, err = io.Copy(outWriter, srcReader)
		}
		if err == io.EOF {
			err = nil
		}
		_ = outWriter.CloseWithError(err)
	}()
	return outReader, nil
}

// Update writes the object content.
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	modTime := src.ModTime(ctx)
	if modTime.IsZero() {
		modTime = time.Now()
	}
	reader := &AdbReader{r: in}
	p := normalizeRemote(o.Remote(), o.fs.root)
	if err := o.fs.device.Push(reader, o.fs.toDevicePath(p), modTime); err != nil {
		return err
	}

	refreshed, err := o.fs.findObject(o.Remote())
	if err != nil {
		return nil
	}
	o.info = refreshed.info
	o.path = refreshed.path
	return nil
}

// Remove deletes the object.
func (o *Object) Remove(ctx context.Context) error {
	p := normalizeRemote(o.Remote(), o.fs.root)
	cmd := "rm " + shellQuote(o.fs.toDevicePath(p))
	out, err := o.fs.device.RunShellCommand(cmd)
	_ = out
	return err
}

func cleanRemote(remote string) string {
	remote = strings.TrimPrefix(remote, "/")
	if remote == "." {
		return ""
	}
	return remote
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// HACK: eofFixReader works around readers that return (n > 0, io.EOF) by
// returning bytes first and deferring EOF to the next read. Wait fix in gadb lib.
type AdbReader struct {
	r      io.Reader
	hitEOF bool
}

func (r *AdbReader) Read(p []byte) (int, error) {
	if r.hitEOF {
		return 0, io.EOF
	}
	n, err := r.r.Read(p)
	if err == io.EOF && n > 0 {
		r.hitEOF = true
		return n, nil
	}
	return n, err
}
