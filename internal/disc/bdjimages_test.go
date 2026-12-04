package disc

import (
	"archive/zip"
	"bytes"
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
)

// mapSource is a folder-backed disc whose listings and member reads come
// from an in-memory tree.
type mapSource struct{ fsys fstest.MapFS }

func (s mapSource) Open(_ context.Context, name string) (File, error) {
	f, err := s.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	return f.(File), nil
}

func (mapSource) OpenImage(context.Context) (File, error) { return nil, fs.ErrNotExist }

func (s mapSource) ReadDir(_ context.Context, name string) ([]fs.DirEntry, error) {
	return fs.ReadDir(s.fsys, name)
}

func jarWith(t *testing.T, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range names {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("payload " + name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// strippedDisc mirrors a release posted without its image files: the JAR
// resource directory keeps only XML/TXT/BIN and the archive only classes.
func strippedDisc(t *testing.T) fstest.MapFS {
	return fstest.MapFS{
		"BDMV/index.bdmv":                    {Data: []byte("INDX")},
		"BDMV/JAR/00000.jar":                 {Data: jarWith(t, "META-INF/MANIFEST.MF", "com/studio/Xlet.class", "com/studio/menu.xml")},
		"BDMV/JAR/03001/projectsettings.xml": {Data: []byte("<settings/>")},
		"BDMV/JAR/03001/strings.txt":         {Data: []byte("PLAY")},
		"BDMV/JAR/03001/layout/menu.bin":     {Data: []byte{1, 2, 3}},
	}
}

func TestBDJImagesMissingWhenReleaseHasNoImages(t *testing.T) {
	missing, err := BDJImagesMissing(t.Context(), mapSource{strippedDisc(t)})
	if err != nil || !missing {
		t.Fatalf("BDJImagesMissing = %v, %v; want true, nil", missing, err)
	}
}

func TestBDJImagesPresentAsLooseFile(t *testing.T) {
	for _, name := range []string{"BDMV/JAR/03001/images/Play.PNG", "BDMV/JAR/03001/bg.jpeg", "BDMV/JAR/00000/logo.gif"} {
		disc := strippedDisc(t)
		disc[name] = &fstest.MapFile{Data: []byte("image")}
		missing, err := BDJImagesMissing(t.Context(), mapSource{disc})
		if err != nil || missing {
			t.Fatalf("%s: BDJImagesMissing = %v, %v; want false, nil", name, missing, err)
		}
	}
}

func TestBDJImagesPresentOnlyInsideJar(t *testing.T) {
	disc := strippedDisc(t)
	disc["BDMV/JAR/00001.jar"] = &fstest.MapFile{Data: jarWith(t, "com/studio/Menu.class", "images/button_on.png")}
	missing, err := BDJImagesMissing(t.Context(), mapSource{disc})
	if err != nil || missing {
		t.Fatalf("BDJImagesMissing = %v, %v; want false, nil", missing, err)
	}
}

func TestBDJImagesUnreadableJarKeepsMenu(t *testing.T) {
	disc := strippedDisc(t)
	disc["BDMV/JAR/00001.jar"] = &fstest.MapFile{Data: []byte("not a zip archive")}
	missing, err := BDJImagesMissing(t.Context(), mapSource{disc})
	if err == nil || missing {
		t.Fatalf("BDJImagesMissing = %v, %v; want false with an error", missing, err)
	}
}

func TestBDJImagesUnlistableSourceKeepsMenu(t *testing.T) {
	missing, err := BDJImagesMissing(t.Context(), mapSource{fstest.MapFS{"BDMV/index.bdmv": {Data: []byte("INDX")}}})
	if err == nil || missing {
		t.Fatalf("BDJImagesMissing without BDMV/JAR = %v, %v; want false with an error", missing, err)
	}
}
