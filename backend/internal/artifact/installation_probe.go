package artifact

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"cloud.google.com/go/storage"
)

const installationProbeKey = ".coyote-installation-probe"
const installationProbeContents = "coyote installation probe\n"

func (store *FilesystemStore) ProbeInstallationAccess(ctx context.Context) (result error) {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	root, openErr := store.openRoot()
	if openErr != nil {
		return openErr
	}
	defer func() { _ = root.Close() }()
	file, createErr := root.OpenFile(installationProbeKey, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if createErr != nil {
		return createErr
	}
	defer func() { result = errors.Join(result, root.Remove(installationProbeKey)) }()
	_, writeErr := file.WriteString(installationProbeContents)
	if result = errors.Join(writeErr, file.Close()); result != nil {
		return result
	}
	reader, readErr := root.Open(installationProbeKey)
	if readErr != nil {
		return readErr
	}
	return errors.Join(readInstallationProbe(reader), reader.Close(), ctx.Err())
}

func (store *GCSStore) ProbeInstallationAccess(ctx context.Context) (result error) {
	object := store.client.Bucket(store.bucket).Object(store.objectName(installationProbeKey))
	writer := object.If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	writer.ChunkSize = 0
	_, writeErr := writer.Write([]byte(installationProbeContents))
	if result = errors.Join(writeErr, writer.Close()); result != nil {
		return result
	}
	created := object.Generation(writer.Attrs().Generation)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if deleteErr := created.Delete(cleanupCtx); !errors.Is(deleteErr, storage.ErrObjectNotExist) {
			result = errors.Join(result, deleteErr)
		}
	}()
	reader, readErr := created.NewReader(ctx)
	if readErr != nil {
		return readErr
	}
	return errors.Join(readInstallationProbe(reader), reader.Close())
}

func readInstallationProbe(reader io.Reader) error {
	body, err := io.ReadAll(io.LimitReader(reader, int64(len(installationProbeContents)+1)))
	if err != nil {
		return err
	}
	if string(body) != installationProbeContents {
		return errors.New("storage probe returned unexpected data")
	}
	return nil
}
