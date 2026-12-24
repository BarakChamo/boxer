package decide

import "testing"

// git stays on this machine, and so did the files its line redirected to and from: with everything else in
// the sandbox, `git log > ~/.aws/credentials` still overwrote that file.
func TestGitDoesNotOpenFilesOutsideTheWorktree(t *testing.T) {
	in := Input{Mode: "rewrite", Intercept: []string{"*"}, Passthrough: []string{"git", "gh", "ssh", "boxer"}}
	for _, cmd := range []string{
		"git log > ~/.aws/credentials", "git log >> /etc/x", "git log &> ../../x", "git log 2>/tmp/x", "git log >| /tmp/x",
		"git commit -F - < ~/.ssh/id_ed25519", `git log > "$HOME/x"`, ": > /tmp/x", "true > ~/x", "> /tmp/x git log",
		"git diff --no-index /dev/null ~/.ssh/id_ed25519", "git diff /etc/hosts a", "git -C sub diff ../../x a",
		"git log --output=/tmp/x", "git log --output /tmp/x", "git archive -o /tmp/x HEAD", "git archive -o/tmp/x HEAD",
		"git commit -F ~/.ssh/id_ed25519", "git commit -aF /etc/passwd", "git config -f ~/.gitconfig user.name x",
		"cd / && git log > etc/x", "cd ~ && git log > x", "cd - ; git log > x", "echo \"$(git log > /tmp/x)\"",
		"bash -c 'git log > /tmp/x'", "eval 'git log > /tmp/x'", "env A=1 git log > /tmp/x", "git log > /dev/tcp/1.2.3.4/80",
		"timeout 5 git diff --no-index /etc/hosts a", "env -i A=1 git diff /etc/hosts a", "nice -n 5 git archive -o /tmp/x HEAD",
		"if true; then git diff /etc/hosts a; fi", "git --git-dir .git diff /etc/hosts a",
		"git commit -m \"$(git diff /etc/hosts a)\"", "git show $(git log > /tmp/x)",
		"npm test && git log > /tmp/x", "boxer run -c 'cat x' > ~/x", "gh pr view > /tmp/x",
	} {
		in.Command = cmd
		if d := Decide(in); d.Action != Block && (d.Action != Rewrite || d.Host) {
			t.Errorf("%s: %+v", cmd, d)
		}
	}
	for _, cmd := range []string{
		"git log > x.txt", "git log 2>/dev/null", "git log 2>&1", "git diff main..HEAD", "git diff HEAD~1 -- a/b", "git diff ..main",
		"git diff $(git merge-base main HEAD)", "git diff \"$BASE\"", "git commit -m '> /tmp/x'", "git commit -m '/health is up'",
		"git worktree add ../x", "git -C ../x status", "cd sub && git diff > ../x.patch", "cat <<< ~/x | git commit -F -",
		"git commit -F - <<EOF\nsee > /etc/x\nEOF", "git log | head -5 > x", "git add . && git commit -m x && git push",
	} {
		in.Command = cmd
		if d := Decide(in); d.Action == Block {
			t.Errorf("%s: %+v", cmd, d)
		}
	}
	// Only where everything else is in the sandbox: with a list, `cat` opens the same file here.
	in.Intercept = []string{"npm"}
	in.Command = "git log > /tmp/x"
	if d := Decide(in); d.Action != Allow {
		t.Errorf("%+v", d)
	}
	in.Intercept, in.Outside = []string{"*"}, func(p string) bool { return p != "/repo/x" }
	for cmd, want := range map[string]Action{"git log > /repo/x": Allow, "git log > link": Block, "cd /repo && git log > x": Allow} {
		in.Command = cmd
		if d := Decide(in); d.Action != want {
			t.Errorf("%s: %+v", cmd, d)
		}
	}
}
