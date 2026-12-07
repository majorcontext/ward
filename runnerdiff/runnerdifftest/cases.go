package runnerdifftest

import (
	"strings"

	"github.com/majorcontext/ward/runnerdiff"
)

var long = strings.Repeat("line\n", 5)

// Cases are the diffs that every runner gives alike.
var Cases = []Case{
	{Name: "no base", After: Files{"a": "a\n"}, WantErr: "the request has no base"},
	{Name: "same tree", Before: Files{"a": "a\n"}, After: Files{"a": "a\n"}},
	{Name: "change with context", Before: Files{"a.txt": long + "old\n" + long}, After: Files{"a.txt": long + "new\n" + long + "tail\n"}, Want: `diff --git a/a.txt b/a.txt
index fa6ce5e57cf8d5165b865176d673297e8512e9b3..c4dc209a02b774bcacb880f2a7359ead468767cc 100644
--- a/a.txt
+++ b/a.txt
@@ -3,9 +3,10 @@ line
 line
 line
 line
-old
+new
 line
 line
 line
 line
 line
+tail
`},
	{Name: "add and delete", Before: Files{"gone.txt": "gone\n", "keep": "k\n"}, After: Files{"keep": "k\n", "dir/new.txt": "new\n"}, Want: `diff --git a/dir/new.txt b/dir/new.txt
new file mode 100644
index 0000000000000000000000000000000000000000..3e757656cf36eca53338e520d134963a44f793f8
--- /dev/null
+++ b/dir/new.txt
@@ -0,0 +1 @@
+new
diff --git a/gone.txt b/gone.txt
deleted file mode 100644
index 286c5f5776916d7d7d5849988ca9d83e722cf9c2..0000000000000000000000000000000000000000
--- a/gone.txt
+++ /dev/null
@@ -1 +0,0 @@
-gone
`},
	{Name: "no newline at end", Before: Files{"a": "a"}, After: Files{"a": "b"}, Want: `diff --git a/a b/a
index 2e65efe2a145dda7ee51d1741299f848e5bf752e..63d8dbd40c23542e740659a7168a0ce3138ea748 100644
--- a/a
+++ b/a
@@ -1 +1 @@
-a
\ No newline at end of file
+b
\ No newline at end of file
`},
	{Name: "empty file", Before: Files{"keep": "k\n"}, After: Files{"keep": "k\n", "empty": ""}, Want: `diff --git a/empty b/empty
new file mode 100644
index 0000000000000000000000000000000000000000..e69de29bb2d1d6434b8b29ae775ad8c2e48c5391
--- /dev/null
+++ b/empty
`},
	{Name: "mode change", Before: Files{"run.sh": "echo\n"}, After: Files{"run.sh": "exec:echo\n"}, Want: `diff --git a/run.sh b/run.sh
old mode 100644
new mode 100755
`},
	{Name: "file to symbolic link", Before: Files{"a": "a\n", "l": "l\n"}, After: Files{"a": "a\n", "l": "symlink:a"}, Want: `diff --git a/l b/l
deleted file mode 100644
index 1f9d725a9de833a65966881dce2e907b86e72c5e..0000000000000000000000000000000000000000
--- a/l
+++ /dev/null
@@ -1 +0,0 @@
-l
diff --git a/l b/l
new file mode 120000
index 0000000000000000000000000000000000000000..2e65efe2a145dda7ee51d1741299f848e5bf752e
--- /dev/null
+++ b/l
@@ -0,0 +1 @@
+a
\ No newline at end of file
`},
	{Name: "file to directory", Before: Files{"x": "x\n", "x-1": "1\n"}, After: Files{"x/y": "y\n", "x-1": "2\n"}, Want: `diff --git a/x b/x
deleted file mode 100644
index 587be6b4c3f93f93c489c0111bba5596147a26cb..0000000000000000000000000000000000000000
--- a/x
+++ /dev/null
@@ -1 +0,0 @@
-x
diff --git a/x-1 b/x-1
index d00491fd7e5bb6fa28c517a0bb32b8b506539d4d..0cfbf08886fca9a91cb753ec8734c84fcbe52c9f 100644
--- a/x-1
+++ b/x-1
@@ -1 +1 @@
-1
+2
diff --git a/x/y b/x/y
new file mode 100644
index 0000000000000000000000000000000000000000..975fbec8256d3e8a3797e7a3611380f27c49f4ac
--- /dev/null
+++ b/x/y
@@ -0,0 +1 @@
+y
`},
	{Name: "binary", Before: Files{"b.bin": "a\x00b"}, After: Files{"b.bin": "a\x00c"}, Want: `diff --git a/b.bin b/b.bin
index 20b5be91886d0b6f26dc98a225c0dac05fe2c86e..88f37001cec36655decf891d4244853aaa51a00a 100644
Binary files a/b.bin and b/b.bin differ
`},
	{Name: "submodule", Before: Files{"keep": "k\n"}, After: Files{"keep": "k\n", "sub": "submodule:" + strings.Repeat("ab", 20)}, Want: `diff --git a/sub b/sub
new file mode 160000
index 0000000000000000000000000000000000000000..abababababababababababababababababababab
Binary files /dev/null and b/sub differ
`},
	{Name: "nested directories in order", Before: Files{"a/b/c": "1\n", "a-b": "1\n"}, After: Files{"a/b/c": "2\n", "a-b": "2\n"}, Want: `diff --git a/a-b b/a-b
index d00491fd7e5bb6fa28c517a0bb32b8b506539d4d..0cfbf08886fca9a91cb753ec8734c84fcbe52c9f 100644
--- a/a-b
+++ b/a-b
@@ -1 +1 @@
-1
+2
diff --git a/a/b/c b/a/b/c
index d00491fd7e5bb6fa28c517a0bb32b8b506539d4d..0cfbf08886fca9a91cb753ec8734c84fcbe52c9f 100644
--- a/a/b/c
+++ b/a/b/c
@@ -1 +1 @@
-1
+2
`},
	{Name: "file to directory charges its name once", Before: Files{"x": "x\n"}, After: Files{"x/y": "y\n"}, Limits: runnerdiff.Limits{Bytes: 900}, Want: `diff --git a/x b/x
deleted file mode 100644
index 587be6b4c3f93f93c489c0111bba5596147a26cb..0000000000000000000000000000000000000000
--- a/x
+++ /dev/null
@@ -1 +0,0 @@
-x
diff --git a/x/y b/x/y
new file mode 100644
index 0000000000000000000000000000000000000000..975fbec8256d3e8a3797e7a3611380f27c49f4ac
--- /dev/null
+++ b/x/y
@@ -0,0 +1 @@
+y
`},
	{Name: "too large", Before: Files{"a": "a\n"}, After: Files{"a": strings.Repeat("b\n", 64)}, Limits: runnerdiff.Limits{Bytes: 64}, WantErr: "diff too large"},
	{Name: "too many entries", Before: Files{"a": "a\n", "b": "b\n"}, After: Files{"a": "c\n", "b": "d\n"}, Limits: runnerdiff.Limits{Entries: 3}, WantErr: "diff too large"},
	{Name: "a path that needs quoting", Before: Files{"a": "a\n"}, After: Files{"a": "a\n", "x\ny": "x\n"}, WantErr: `diff failed: path "x\ny" needs quoting, which the diff does not do`},
}
