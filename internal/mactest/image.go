package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"
)

// Tart's standalone OCI layout. Check the exact manifest bytes and
// reconstructed members, including config and NVRAM, before any boot.
const layerType = "application/vnd.cirruslabs.tart."
const annotation = "org.cirruslabs.tart."

type imageManifest struct {
	raw           []byte
	Local         *localManifest `json:"local,omitempty"`
	SchemaVersion int
	MediaType     string
	Layers        []struct {
		MediaType, Digest string
		Size              int64
		Annotations       map[string]string
	}
}

func readManifest(f *os.File, image string) *imageManifest {
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	sum := sha256.Sum256(data)
	var manifest imageManifest
	if localImage(image) {
		if err != nil || len(data) > 1<<20 || localPrefix+hex.EncodeToString(sum[:]) != image || json.Unmarshal(data, &manifest) != nil || manifest.Local == nil {
			return nil
		}
		manifest.raw = data
		return &manifest
	}
	if err != nil || len(data) > 1<<20 || imagePrefix+hex.EncodeToString(sum[:]) != image ||
		json.Unmarshal(data, &manifest) != nil || manifest.Local != nil || manifest.SchemaVersion != 2 ||
		manifest.MediaType != "application/vnd.oci.image.manifest.v1+json" || len(manifest.Layers) < 3 {
		return nil
	}
	manifest.raw = data
	return &manifest
}

func (m *imageManifest) verifyStopped(ctx context.Context, base *vmFiles) bool {
	for i, f := range base.files {
		info, err := f.Stat()
		if err != nil {
			return false
		}
		base.frozen[i] = info
	}
	return base.bound() && m.matches(ctx, base) && base.bound()
}

func (m *imageManifest) matches(ctx context.Context, vm *vmFiles) bool {
	if m.Local != nil {
		hashes, ok := memberHashes(ctx, vm)
		return ok && hashes == m.Local.Members
	}
	buf := make([]byte, 1<<20)
	var diskOffset int64
	for i, layer := range m.Layers {
		file, size, want, offset := vm.files[2], layer.Size, layer.Digest, int64(0)
		switch {
		case i == 0 && layer.MediaType == layerType+"config.v1":
			file = vm.files[0]
		case i == len(m.Layers)-1 && layer.MediaType == layerType+"nvram.v1":
			file = vm.files[1]
		case i > 0 && i < len(m.Layers)-1 && layer.MediaType == layerType+"disk.v2":
			n, err := strconv.ParseInt(layer.Annotations[annotation+"uncompressed-size"], 10, 64)
			if err != nil || n <= 0 || n > (1<<40)-diskOffset {
				return false
			}
			size, want, offset = n, layer.Annotations[annotation+"uncompressed-content-digest"], diskOffset
			diskOffset += n
		default:
			return false
		}
		if size <= 0 || !strings.HasPrefix(want, "sha256:") {
			return false
		}
		st, err := file.Stat()
		if err != nil || (file != vm.files[2] && st.Size() != size) || st.Size()-offset < size {
			return false
		}
		hash := sha256.New()
		for size > 0 {
			if ctx.Err() != nil {
				return false
			}
			chunk := buf[:min(int64(len(buf)), size)]
			if _, err := file.ReadAt(chunk, offset); err != nil {
				return false
			}
			hash.Write(chunk)
			offset += int64(len(chunk))
			size -= int64(len(chunk))
		}
		if "sha256:"+hex.EncodeToString(hash.Sum(nil)) != want {
			return false
		}
	}
	st, err := vm.files[2].Stat()
	return err == nil && st.Size() == diskOffset
}
