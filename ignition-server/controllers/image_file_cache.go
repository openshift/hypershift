package controllers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/openshift/hypershift/support/releaseinfo/registryclient"

	ctrl "sigs.k8s.io/controller-runtime"
)

var log = ctrl.Log.WithName("image-cache")

func NewImageFileCache(workDir string) (*imageFileCache, error) {
	cacheDir, err := os.MkdirTemp(workDir, "cache-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create cache directory: %w", err)
	}

	return &imageFileCache{
		cacheMap:       make(map[cacheKey]cacheValue),
		absentFiles:    make(map[cacheKey]struct{}),
		dirCacheMap:    make(map[dirCacheKey]string),
		refLocks:       make(map[string]*sync.Mutex),
		cacheDir:       cacheDir,
		regClient:      registryclient.ExtractImageFile,
		multiRegClient: registryclient.ExtractImageFilesMulti,
		mutex:          sync.RWMutex{},
	}, nil
}

// Caching wrapper around the registry client function "regClient".
// All files returned by the function are cached as files in a sub-directory of "cacheDir".
// The cached files never expire, but can be automatically re-downloaded if they become corrupted.
type imageFileCache struct {
	cacheMap       map[cacheKey]cacheValue
	absentFiles    map[cacheKey]struct{}
	dirCacheMap    map[dirCacheKey]string
	refLocks       map[string]*sync.Mutex
	cacheDir       string
	regClient      regClient      // wrapped registryclient single-file function
	multiRegClient multiRegClient // wrapped registryclient multi-target function
	mutex          sync.RWMutex
}

type checksum []byte
type regClient func(ctx context.Context, imageRef string, pullSecret []byte, file string, out io.Writer) error
type multiRegClient func(ctx context.Context, imageRef string, pullSecret []byte, exactFiles map[string]io.Writer, dirPattern string, outputDir string) (map[string]bool, error)

type cacheKey struct {
	imageRef  string
	imageFile string
}

type dirCacheKey struct {
	imageRef   string
	dirPattern string
}

type cacheValue struct {
	fileName string
	fileSha  checksum
}

func (c *imageFileCache) getRefLock(imageRef string) *sync.Mutex {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.refLocks == nil {
		c.refLocks = make(map[string]*sync.Mutex)
	}
	l, ok := c.refLocks[imageRef]
	if !ok {
		l = &sync.Mutex{}
		c.refLocks[imageRef] = l
	}
	return l
}

func (c *imageFileCache) extractImageFile(ctx context.Context, imageRef string, pullSecret []byte, imageFile string, out io.Writer) error {
	key := cacheKey{imageRef: imageRef, imageFile: imageFile}

	c.mutex.RLock()
	file, ok := c.cacheMap[key]
	c.mutex.RUnlock()

	if ok && cacheFileIsValid(file) {
		log.Info("retrieved cached file", "imageRef", imageRef, "file", imageFile)
		return returnCacheFile(file.fileName, out)
	}

	// Serialize downloads for the same imageRef while allowing different images
	// to download concurrently.
	refLock := c.getRefLock(imageRef)
	refLock.Lock()
	defer refLock.Unlock()

	// Another thread could have added the file to cache while we were waiting for refLock, check again...
	c.mutex.RLock()
	file, ok = c.cacheMap[key]
	c.mutex.RUnlock()
	if ok && cacheFileIsValid(file) {
		log.Info("retrieved cached file", "imageRef", imageRef, "file", imageFile)
		return returnCacheFile(file.fileName, out)
	}

	// No, image file really is not in the cache or checksum test failed - download from the registry...
	newFileName, err := downloadImageFile(ctx, c.regClient, imageRef, pullSecret, imageFile, c.cacheDir)
	if err != nil {
		return err
	}

	newFileSha, err := calcFileChecksum(newFileName)
	if err != nil {
		return err
	}

	c.mutex.Lock()
	c.cacheMap[key] = cacheValue{newFileName, newFileSha}
	c.mutex.Unlock()
	log.Info("downloaded and cached file", "imageRef", imageRef, "file", imageFile)

	return returnCacheFile(newFileName, out)
}

func (c *imageFileCache) lookupUncached(imageRef string, candidateFiles []string, dirPattern string) (missingFiles []string, cachedDir string) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()

	for _, f := range candidateFiles {
		key := cacheKey{imageRef: imageRef, imageFile: f}
		if c.absentFiles != nil {
			if _, absent := c.absentFiles[key]; absent {
				continue
			}
		}
		val, ok := c.cacheMap[key]
		if !ok || !cacheFileIsValid(val) {
			missingFiles = append(missingFiles, f)
		}
	}
	if dirPattern != "" && c.dirCacheMap != nil {
		if d, ok := c.dirCacheMap[dirCacheKey{imageRef: imageRef, dirPattern: dirPattern}]; ok {
			if info, err := os.Stat(d); err == nil && info.IsDir() {
				cachedDir = d
			}
		}
	}
	return missingFiles, cachedDir
}

func (c *imageFileCache) commitExtractedFiles(imageRef string, tmpFiles map[string]*os.File, found map[string]bool) error {
	for imgFile, f := range tmpFiles {
		name := f.Name()
		closeErr := f.Close()
		if !found[imgFile] {
			_ = os.Remove(name)
			c.mutex.Lock()
			if c.absentFiles == nil {
				c.absentFiles = make(map[cacheKey]struct{})
			}
			c.absentFiles[cacheKey{imageRef: imageRef, imageFile: imgFile}] = struct{}{}
			c.mutex.Unlock()
			continue
		}
		if closeErr != nil {
			_ = os.Remove(name)
			return fmt.Errorf("failed to close cache file: %w", closeErr)
		}
		sha, err := calcFileChecksum(name)
		if err != nil {
			_ = os.Remove(name)
			return err
		}
		c.mutex.Lock()
		c.cacheMap[cacheKey{imageRef: imageRef, imageFile: imgFile}] = cacheValue{name, sha}
		c.mutex.Unlock()
		log.Info("downloaded and cached file", "imageRef", imageRef, "file", imgFile)
	}
	return nil
}

// extractImageFilesAndDir prefetches any uncached candidate files into the
// file cache and extracts files matching dirPattern into outputDir in a single
// pass through imageRef's OCI layers. Missing candidate files (such as optional
// RHEL version-suffixed binaries) are silently ignored and not cached.
func (c *imageFileCache) extractImageFilesAndDir(ctx context.Context, imageRef string, pullSecret []byte, candidateFiles []string, dirPattern string, outputDir string) error {
	refLock := c.getRefLock(imageRef)
	refLock.Lock()
	defer refLock.Unlock()

	missingFiles, cachedDir := c.lookupUncached(imageRef, candidateFiles, dirPattern)
	needDir := dirPattern != "" && cachedDir == ""
	if len(missingFiles) > 0 || needDir {
		multiClient := c.multiRegClient
		if multiClient == nil {
			multiClient = registryclient.ExtractImageFilesMulti
		}

		tmpFiles := make(map[string]*os.File, len(missingFiles))
		exactWriters := make(map[string]io.Writer, len(missingFiles))
		cleanupTmpFiles := func() {
			for _, f := range tmpFiles {
				_ = f.Close()
				_ = os.Remove(f.Name())
			}
		}

		for _, imgFile := range missingFiles {
			f, err := os.CreateTemp(c.cacheDir, filepath.Base(imgFile)+"-*")
			if err != nil {
				cleanupTmpFiles()
				return fmt.Errorf("failed to create cache file: %w", err)
			}
			tmpFiles[imgFile] = f
			exactWriters[imgFile] = f
		}

		var tmpDir string
		activePattern := ""
		if needDir {
			var err error
			tmpDir, err = os.MkdirTemp(c.cacheDir, "dir-*")
			if err != nil {
				cleanupTmpFiles()
				return fmt.Errorf("failed to create cache dir: %w", err)
			}
			activePattern = dirPattern
		}

		found, err := multiClient(ctx, imageRef, pullSecret, exactWriters, activePattern, tmpDir)
		if err != nil {
			cleanupTmpFiles()
			if tmpDir != "" {
				_ = os.RemoveAll(tmpDir)
			}
			genericErrStr := shaRegex.ReplaceAllString(err.Error(), "")
			return fmt.Errorf("failed to extract image files: %w", errors.New(genericErrStr))
		}

		if err := c.commitExtractedFiles(imageRef, tmpFiles, found); err != nil {
			return err
		}

		if needDir {
			c.mutex.Lock()
			if c.dirCacheMap == nil {
				c.dirCacheMap = make(map[dirCacheKey]string)
			}
			c.dirCacheMap[dirCacheKey{imageRef: imageRef, dirPattern: dirPattern}] = tmpDir
			c.mutex.Unlock()
			cachedDir = tmpDir
			log.Info("downloaded and cached directory", "imageRef", imageRef, "pattern", dirPattern)
		}
	}

	if dirPattern != "" && outputDir != "" && cachedDir != "" {
		return copyDirContents(cachedDir, outputDir)
	}
	return nil
}

func copyDirContents(srcDir, dstDir string) error {
	return filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dstDir, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.Create(target)
		if err != nil {
			return err
		}
		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Close()
			return err
		}
		return dst.Close()
	})
}

func cacheFileIsValid(file cacheValue) bool {
	checksum, err := calcFileChecksum(file.fileName)
	if err != nil {
		log.Error(err, "failed to calculate checksum of cached file", "file", file.fileName)
		return false
	}

	if !bytes.Equal(checksum, file.fileSha) {
		log.Error(err, "cache file is corrupted", "file", file.fileName)
		return false
	}
	return true
}

func calcFileChecksum(file string) (checksum, error) {
	f, err := os.Open(file)
	if err != nil {
		log.Error(err, "failed to open file", "file", file)
		return nil, err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		log.Error(err, "failed to calculate checksum of file", "file", file)
		return nil, err
	}

	return h.Sum(nil), nil
}

func returnCacheFile(fullCacheFileName string, out io.Writer) error {
	file, err := os.Open(fullCacheFileName)
	if err != nil {
		return fmt.Errorf("failed to open cache file: %w", err)
	}
	defer file.Close()
	if _, err := io.Copy(out, file); err != nil {
		return fmt.Errorf("failed to copy cache file: %w", err)
	}
	return nil
}

var shaRegex = regexp.MustCompile(`\ssha256:[a-fA-F0-9]{64}`)

func downloadImageFile(ctx context.Context, regClient regClient, imageRef string, pullSecret []byte, imageFile string, cacheDir string) (_ string, err error) {
	newFile, err := os.CreateTemp(cacheDir, filepath.Base(imageFile)+"-*")
	if err != nil {
		return "", fmt.Errorf("failed to create cache file: %w", err)
	}

	defer func() {
		closeErr := newFile.Close()
		if closeErr != nil && err == nil {
			err = fmt.Errorf("failed to close cache file: %w", closeErr)
		}
	}()

	if err = regClient(ctx, imageRef, pullSecret, imageFile, newFile); err != nil {
		// Generalize the error by removing any layer specific sha256 values to avoid
		// cascading reconciliations caused by small hash changes in the resource status repeatedly.
		genericErrStr := shaRegex.ReplaceAllString(err.Error(), "")
		return "", fmt.Errorf("failed to extract image file: %w", errors.New(genericErrStr))
	}

	return newFile.Name(), nil
}
