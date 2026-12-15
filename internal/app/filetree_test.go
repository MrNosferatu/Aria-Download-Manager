package app_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/testkit"
)

const treeScript = `
const files = [1, 2, 10, 11, 19].map((n, i) => ({index: String(i + 1), path: ` + "`/dl/Pack/Shot (${n}).jpg`" + `,
  length: n * 100, completedLength: n * 10}))
  .concat([{index: '6', path: '/dl/Pack/extra/b.txt', length: 5, completedLength: 5},
           {index: '7', path: '/dl/Pack/extra/a.txt', length: 7, completedLength: 0}]);
const root = treeBuild(files, '/dl');
const levels = {'2': 0, '6': 3};
const rows = treeRows(root, levels, {}, '', 'name', false);
const inner = rows.slice(1);
const out = {
  top: root.name,
  order: rows.map((r) => r.name),
  folder: [inner[0].state, inner[0].level],
  folderTotals: [inner[0].size, inner[0].wanted, inner[0].wantedDone],
  allSkipped: treeRows(root, {'6': 0, '7': 0}, {}, '', 'name', false)[1].level,
  sameLevel: treeRows(root, {'6': 2, '7': 2}, {}, '', 'name', false)[1].level,
  skipAndNormal: treeRows(root, {'6': 0}, {}, '', 'name', false)[1].level,
  folded: treeRows(root, levels, {'/Pack/extra': true}, '', 'name', false).map((r) => r.name),
  bySize: treeRows(root, levels, {}, '', 'size', true).filter((r) => !r.isDir && r.depth === 1).map((r) => r.name)[0],
  filtered: treeRows(root, levels, {}, 'a.t', 'name', false).map((r) => r.name),
  summary: treeSummary(files, levels),
  chosen: treeSetChosen(levels, ['2', '7'], true),
  pickOne: treePick(rows, {}, '', rows[1].key, false, false).picked,
  pickRange: Object.keys(treePick(rows, {[rows[1].key]: true}, rows[1].key, rows[3].key, true, false).picked).length,
  pickFolder: treePickedIndices(rows, {[rows[1].key]: true}).sort(),
};
console.log(JSON.stringify(out));
`

// The file tree is shared word for word by the extension and the DankBar
// plugin; its own checks run under Node.
func TestFileTree(t *testing.T) {
	c := testkit.New(t)
	root, _ := filepath.Abs("../..")
	ext, _ := os.ReadFile(filepath.Join(root, "extension/lib/filetree-core.js"))
	plugin, _ := os.ReadFile(filepath.Join(root, "dms-plugin/lib/FileTree.js"))
	c.Check("the extension and the DankBar plugin carry the same file tree", len(ext) > 0 && bytes.Equal(ext, plugin))
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	raw, err := exec.Command(node, "-e", string(ext)+treeScript).Output()
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Top           string
		Order         []string
		Folder        []int
		FolderTotals  []int
		AllSkipped    int
		SameLevel     int
		SkipAndNormal int
		Folded        []string
		BySize        string
		Filtered      []string
		Summary       map[string]int
		Chosen        map[string]int
		PickOne       map[string]any
		PickRange     int
		PickFolder    []string
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	c.Check("the torrent's own top folder is kept as a row", out.Top == "Pack" && out.Order[0] == "Pack", out.Order)
	c.Check("folders first, then files in natural order", slices.Equal(out.Order, []string{"Pack", "extra", "a.txt", "b.txt",
		"Shot (1).jpg", "Shot (2).jpg", "Shot (10).jpg", "Shot (11).jpg", "Shot (19).jpg"}), out.Order)
	c.Check("a folder with differing priorities reads as mixed", slices.Equal(out.Folder, []int{2, -1}), out.Folder)
	c.Check("a folder counts all its bytes, the wanted ones, and what of those is done",
		slices.Equal(out.FolderTotals, []int{12, 12, 5}), out.FolderTotals)
	c.Check("a folder whose files are all skipped reads as Skip", out.AllSkipped == 0, out.AllSkipped)
	c.Check("files that agree give the folder their priority", out.SameLevel == 2, out.SameLevel)
	c.Check("a skipped file beside a wanted one makes the folder Mixed", out.SkipAndNormal == -1, out.SkipAndNormal)
	c.Check("a folded folder hides its files", len(out.Folded) >= 3 &&
		slices.Equal(out.Folded[:3], []string{"Pack", "extra", "Shot (1).jpg"}), out.Folded)
	c.Check("sorting by size, biggest first", out.BySize == "Shot (19).jpg", out.BySize)
	c.Check("a filter keeps matching files and their folders", slices.Equal(out.Filtered, []string{"Pack", "extra", "a.txt"}), out.Filtered)
	_, one := out.PickOne["/Pack/extra"]
	c.Check("a click picks one row", len(out.PickOne) == 1 && one, out.PickOne)
	c.Check("Shift picks the range between", out.PickRange == 3, out.PickRange)
	c.Check("a picked folder stands for every file inside it", slices.Equal(out.PickFolder, []string{"6", "7"}), out.PickFolder)
	c.Check("summary counts chosen files and bytes", out.Summary["count"] == 7 && out.Summary["chosen"] == 6 &&
		out.Summary["total"] == 4312 && out.Summary["selected"] == 4112 && len(out.Summary) == 4, out.Summary)
	c.Check("checking a file keeps its own priority, unchecked ones become normal",
		len(out.Chosen) == 3 && out.Chosen["2"] == 1 && out.Chosen["6"] == 3 && out.Chosen["7"] == 1, out.Chosen)
}
