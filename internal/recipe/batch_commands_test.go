package recipe

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/fanout"
)

// batchSandbox runs a built-in recipe's batch command on this machine, with
// the sandbox paths moved under a temporary directory and the workload itself
// (blender, the models, ComfyUI) replaced by stubs. It checks what the scripts
// do around the workload: inputs, sharding, items, and where results go.
type batchSandbox struct {
	r       *Recipe
	root    string
	replace []string
}

func newBatchSandbox(t *testing.T, name string) *batchSandbox {
	t.Helper()
	for _, tool := range []string{"/bin/bash", "python3", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	r, err := Load(name)
	if err != nil {
		t.Fatal(err)
	}
	b := &batchSandbox{r: r, root: t.TempDir()}
	b.replace = []string{"/home/dev", b.root + "/home", "/work/in", b.root + "/work/in"}
	for _, d := range []string{"home/indir", "work/in", "bin", "stubs"} {
		if err := os.MkdirAll(filepath.Join(b.root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func (b *batchSandbox) file(t *testing.T, rel, text string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(b.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

// run returns the output files (relative, sorted), the command's output, and
// whether it exited 0.
func (b *batchSandbox) run(t *testing.T, env ...string) (files []string, log string, ok bool) {
	t.Helper()
	out := filepath.Join(b.root, "home", "out")
	_ = os.RemoveAll(out)
	workdir := strings.NewReplacer(b.replace...).Replace(b.r.Batch.Workdir)
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	argv := b.r.Batch.Argv()
	cmd := exec.Command(argv[0], argv[1], strings.NewReplacer(b.replace...).Replace(argv[2]))
	cmd.Dir = workdir
	cmd.Env = append(os.Environ(), "PATH="+b.root+"/bin:"+os.Getenv("PATH"), "PYTHONPATH="+b.root+"/stubs",
		"PYTHONDONTWRITEBYTECODE=1", "MODALBOX_INPUT="+filepath.Join(b.root, "home", "indir"), "MODALBOX_OUTPUT="+out)
	cmd.Env = append(cmd.Env, env...)
	data, err := cmd.CombinedOutput()
	_ = filepath.Walk(out, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			rel, _ := filepath.Rel(out, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(files)
	return files, string(data), err == nil
}

func shard(i, n int) []string {
	return []string{fmt.Sprintf("MODALBOX_RUN_INDEX=%d", i), fmt.Sprintf("MODALBOX_RUN_COUNT=%d", n)}
}

func TestBuiltinBatchOutputDirsAreLocal(t *testing.T) {
	rs, err := Builtins()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rs {
		if r.Batch == nil {
			t.Errorf("%s has no batch command", r.Name)
			continue
		}
		if err := fanout.ValidateOutputDir("x", r.Batch.OutputDir, r.Batch.Workdir, r.VolumeMounts); err != nil {
			t.Error(err)
		}
		for _, v := range []string{"MODALBOX_INPUT", "MODALBOX_OUTPUT", "MODALBOX_RUN_INDEX", "MODALBOX_RUN_COUNT", "MODALBOX_ITEM"} {
			if !strings.Contains(r.Batch.Command, v) {
				t.Errorf("%s: batch command does not use %s", r.Name, v)
			}
		}
		if r.Status != "untested" {
			t.Errorf("%s: status %s", r.Name, r.Status)
		}
	}
	bad := strings.Replace(minimalBatchRecipe, "/home/dev/out", "/data/out", 1)
	if _, err := Parse([]byte(bad), "x"); err == nil || !strings.Contains(err.Error(), "batch.output_dir") {
		t.Errorf("output_dir on a volume: %v", err)
	}
	if _, err := Parse([]byte(minimalBatchRecipe), "x"); err != nil {
		t.Error(err)
	}
}

const minimalBatchRecipe = `name = "m"
description = "d"
status = "untested"
status_note = "n"
[box]
volumes = ["v:/data"]
[batch]
command = "true"
output_dir = "/home/dev/out"
`

func TestBlenderBatchCommand(t *testing.T) {
	b := newBatchSandbox(t, "blender")
	b.file(t, "bin/blender", `#!/bin/bash
while [ $# -gt 0 ]; do [ "$1" = -o ] && o="$2"; args="$args $1"; shift; done
echo "ARGS$args"
echo x > "${o/\#\#\#\#/0001}.png"
`, 0o755)
	if _, log, ok := b.run(t); ok || !strings.Contains(log, "no .blend files") {
		t.Errorf("no inputs: ok=%v %s", ok, log)
	}
	b.file(t, "home/indir/a b.blend", "", 0o644)
	b.file(t, "work/in/c.blend", "", 0o644)

	files, log, ok := b.run(t)
	if !ok || fmt.Sprint(files) != "[a b/frame_0001.png c/frame_0001.png]" || strings.Contains(log, " -s ") {
		t.Errorf("one sandbox: ok=%v files=%v\n%s", ok, files, log)
	}
	_, log, ok = b.run(t, shard(2, 4)...)
	if !ok || strings.Count(log, " -s +2 -j 4 -a -- ") != 2 {
		t.Errorf("shard: ok=%v\n%s", ok, log)
	}
	files, log, ok = b.run(t, append(shard(2, 4), "MODALBOX_ITEM=c.blend")...)
	if !ok || fmt.Sprint(files) != "[c/frame_0001.png]" || strings.Contains(log, " -s ") {
		t.Errorf("item: ok=%v files=%v\n%s", ok, files, log)
	}
	if _, _, ok := b.run(t, "MODALBOX_ITEM=zz.blend"); ok {
		t.Error("a missing item must fail")
	}
}

func TestImageTo3DBatchCommands(t *testing.T) {
	for name, tc := range map[string]struct {
		workdir string
		stubs   map[string]string
		suffix  []string
	}{
		"hunyuan3d": {"home/Hunyuan3D-2.1", map[string]string{
			"hy3dshape/__init__.py": "",
			"hy3dshape/rembg.py":    "class BackgroundRemover:\n    def __call__(self, i): return i\n",
			"hy3dshape/pipelines.py": "class M:\n    def export(self, p): open(p, 'w').write('x')\n" +
				"class Hunyuan3DDiTFlowMatchingPipeline:\n    @classmethod\n    def from_pretrained(c, n): print('LOADED'); return c()\n    def __call__(self, image): return [M()]\n",
			"textureGenPipeline.py": "class Hunyuan3DPaintConfig:\n    def __init__(self, a, b): pass\n" +
				"class Hunyuan3DPaintPipeline:\n    def __init__(self, c): pass\n    def __call__(self, mesh_path, image_path, output_mesh_path): open(output_mesh_path, 'w').write('x')\n",
		}, []string{".glb", "_textured.glb"}},
		"trellis": {"home/TRELLIS.2", map[string]string{
			"o_voxel.py":            "class G:\n    def export(self, p, extension_webp): open(p, 'w').write('x')\nclass postprocess:\n    @staticmethod\n    def to_glb(**k): return G()\n",
			"trellis2/__init__.py":  "",
			"trellis2/pipelines.py": "class M:\n    vertices = faces = attrs = coords = layout = voxel_size = None\n    def simplify(self, n): pass\nclass Trellis2ImageTo3DPipeline:\n    @classmethod\n    def from_pretrained(c, n): print('LOADED'); return c()\n    def cuda(self): pass\n    def run(self, i): return [M()]\n",
		}, []string{".glb"}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBatchSandbox(t, name)
			b.file(t, tc.workdir+"/.venv/bin/python", "#!/bin/bash\nexec python3 \"$@\"\n", 0o755)
			b.file(t, "stubs/PIL/__init__.py", "", 0o644)
			b.file(t, "stubs/PIL/Image.py", "class I:\n    mode = 'RGB'\ndef open(f): return I()\n", 0o644)
			for p, text := range tc.stubs {
				b.file(t, "stubs/"+p, text, 0o644)
			}
			want := func(names ...string) string {
				var out []string
				for _, n := range names {
					for _, s := range tc.suffix {
						out = append(out, n+s)
					}
				}
				sort.Strings(out)
				return fmt.Sprint(out)
			}
			if _, log, ok := b.run(t); ok || !strings.Contains(log, "no images in") {
				t.Errorf("no inputs: ok=%v %s", ok, log)
			}
			for _, f := range []string{"a.png", "b.png", "c.png"} {
				b.file(t, "home/indir/"+f, "", 0o644)
			}
			if files, log, ok := b.run(t); !ok || fmt.Sprint(files) != want("a", "b", "c") {
				t.Errorf("all: ok=%v %v\n%s", ok, files, log)
			}
			if files, log, ok := b.run(t, shard(0, 2)...); !ok || fmt.Sprint(files) != want("a", "c") {
				t.Errorf("shard 0/2: ok=%v %v\n%s", ok, files, log)
			}
			if files, log, ok := b.run(t, shard(3, 4)...); !ok || len(files) != 0 || strings.Contains(log, "LOADED") {
				t.Errorf("empty shard must succeed without loading the model: ok=%v %v\n%s", ok, files, log)
			}
			if files, log, ok := b.run(t, append(shard(0, 2), "MODALBOX_ITEM=b.png")...); !ok || fmt.Sprint(files) != want("b") {
				t.Errorf("item: ok=%v %v\n%s", ok, files, log)
			}
		})
	}
}

// comfySandbox has a stand-in for ComfyUI that says in $root/booted when it was
// started. A workflow {"id": ID} ends with an error if ID is "bad", and takes
// the server down if it is "crash".
func comfySandbox(t *testing.T) *batchSandbox {
	b := newBatchSandbox(t, "comfyui")
	var ports []string
	for range 2 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		_, p, _ := net.SplitHostPort(l.Addr().String())
		ports = append(ports, p)
	}
	b.replace = append(b.replace, "8188", ports[0], "8189", ports[1])
	b.file(t, "home/ComfyUI/.venv/bin/python", "#!/bin/bash\nexec python3 \"$@\"\n", 0o755)
	b.file(t, "home/ComfyUI/main.py", `import json, os, signal, socketserver, sys, time
from http.server import BaseHTTPRequestHandler, HTTPServer
def stop(*_):
    time.sleep(0.5) # unloading takes a moment
    os._exit(0)
signal.signal(signal.SIGTERM, stop)
with open("`+b.root+`/booted", "a") as f: f.write("%d\n" % os.getpid())
class H(BaseHTTPRequestHandler):
    def send(self, b):
        self.send_response(200); self.end_headers(); self.wfile.write(b)
    def do_POST(self):
        p = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["prompt"]
        if p["id"] == "crash":
            print("CUDA out of memory", file=sys.stderr, flush=True)
            os._exit(1)
        self.send(json.dumps({"prompt_id": p["id"]}).encode())
    def do_GET(self):
        if self.path.startswith("/history/"):
            i = self.path.split("/")[-1]
            st = {"completed": True, "status_str": "error" if i == "bad" else "success"}
            self.send(json.dumps({i: {"status": st, "outputs": {"9": {"images": [{"filename": "o.png", "subfolder": "", "type": "output"}]}}}}).encode())
        else:
            self.send(b"png")
class Server(HTTPServer):
    # HTTPServer also looks up the host name of its address, which can take many
    # seconds per start where DNS does not answer, as on GitHub's macOS runners.
    def server_bind(self):
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = self.server_address[:2]
Server(("127.0.0.1", int(sys.argv[sys.argv.index("--port") + 1])), H).serve_forever()
`, 0o644)
	return b
}

// boots returns the process IDs of the servers started so far.
func (b *batchSandbox) boots() []string {
	data, _ := os.ReadFile(filepath.Join(b.root, "booted"))
	return strings.Fields(string(data))
}

func TestComfyUIBatchCommand(t *testing.T) {
	b := comfySandbox(t)
	for _, n := range []string{"a", "b 2", "c"} {
		b.file(t, "home/indir/"+n+".json", `{"id": "`+n[:1]+`"}`, 0o644)
	}
	if files, log, ok := b.run(t, shard(1, 2)...); !ok || fmt.Sprint(files) != "[b 2-o.png]" {
		t.Errorf("shard: ok=%v %v\n%s", ok, files, log)
	}
	if files, log, ok := b.run(t, "MODALBOX_ITEM=c.json"); !ok || fmt.Sprint(files) != "[c-o.png]" {
		t.Errorf("item: ok=%v %v\n%s", ok, files, log)
	}
	if files, log, ok := b.run(t, "MODALBOX_ITEM="+b.root+"/home/indir/b 2.json"); !ok || fmt.Sprint(files) != "[b 2-o.png]" {
		t.Errorf("absolute item: ok=%v %v\n%s", ok, files, log)
	}
	for _, pid := range b.boots() {
		if exec.Command("/bin/bash", "-c", "kill -0 "+pid).Run() == nil {
			t.Errorf("server %s still runs after the command", pid)
		}
	}
}

// Starting ComfyUI takes minutes of GPU time, so a sandbox without work must not.
func TestComfyUIWithoutWorkDoesNotStartTheServer(t *testing.T) {
	b := comfySandbox(t)
	if _, log, ok := b.run(t); ok || !strings.Contains(log, "no API-format workflows in "+b.root+"/home/indir") {
		t.Errorf("no inputs: ok=%v %s", ok, log)
	}
	b.file(t, "home/indir/a.json", `{"id": "a"}`, 0o644)
	if _, log, ok := b.run(t, "MODALBOX_ITEM=zz.json"); ok || !strings.Contains(log, "no such workflow") {
		t.Errorf("missing item: ok=%v %s", ok, log)
	}
	if files, log, ok := b.run(t, shard(3, 4)...); !ok || len(files) != 0 || !strings.Contains(log, "nothing to do here") {
		t.Errorf("empty shard: ok=%v %v %s", ok, files, log)
	}
	if n := len(b.boots()); n != 0 {
		t.Errorf("the server was started %d times", n)
	}
}

// The log is not a result, but after a failure it is the only explanation, and
// the sandbox is about to be removed.
func TestComfyUIFailureKeepsTheServerLog(t *testing.T) {
	for name, want := range map[string]string{"bad": "bad.json error", "crash": "CUDA out of memory"} {
		b := comfySandbox(t)
		b.file(t, "home/indir/"+name+".json", `{"id": "`+name+`"}`, 0o644)
		files, log, ok := b.run(t)
		if ok || !strings.Contains(log, want) || !strings.Contains(fmt.Sprint(files), "comfyui-server.log") {
			t.Errorf("%s: ok=%v %v\n%s", name, ok, files, log)
		}
	}
}

func TestComfyUIServerThatDiesAtStartFailsAtOnce(t *testing.T) {
	b := comfySandbox(t)
	b.file(t, "home/ComfyUI/main.py", "import sys\nsys.exit('No module named torch')\n", 0o644)
	b.file(t, "home/indir/a.json", `{"id": "a"}`, 0o644)
	// Give up on waiting after a few rounds instead of the script's 600.
	b.file(t, "bin/sleep", "#!/bin/bash\necho >> '"+b.root+"/sleeps'\n[ $(wc -l < '"+b.root+"/sleeps') -lt 200 ] || kill $PPID\nexec /bin/sleep 0.05\n", 0o755)
	_, log, ok := b.run(t)
	if ok || !strings.Contains(log, "exited before it was ready") || !strings.Contains(log, "No module named torch") {
		t.Errorf("ok=%v\n%s", ok, log)
	}
}
