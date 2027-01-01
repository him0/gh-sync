<p align="center"><img src="assets/banner.svg" alt="gh sync: すべてのローカルブランチをコマンド 1 つで最新に" width="100%"></p>

# gh-sync

[English](README.md) | 日本語

[![CI](https://github.com/him0/gh-sync/actions/workflows/ci.yml/badge.svg)](https://github.com/him0/gh-sync/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/him0/gh-sync)](https://github.com/him0/gh-sync/releases/latest)
[![License: MIT](https://img.shields.io/github/license/him0/gh-sync)](LICENSE)

すべてのローカルブランチをコマンド 1 つでリモートの最新状態に追従させ、リモートでマージ・削除済みのブランチを片付ける [GitHub CLI](https://cli.github.com/) 拡張です。

[`hub sync`](https://hub.github.com/hub-sync.1.html) を独自に再実装したもので、[hub](https://github.com/mislav/hub) から gh に移行した人に向いています。

```console
$ gh sync
Updated branch main (was 3f2a1bc).
Updated branch feature/login (was 9d04e7a).
Deleted branch fix/typo (was c81b2d5, merged via #42).
warning: 'wip/experiment' has 2 commits not in 'origin/wip/experiment'; not updated
```

## インストール

```bash
gh extension install him0/gh-sync
```

[GitHub CLI](https://cli.github.com/) 2.0 以降と Git 2.23 以降が必要です。upstream のないブランチやリモートで削除されたブランチが多いときは、Git 2.41 以降のほうが速くなります。macOS・Linux・Windows・FreeBSD 向けにビルド済みバイナリを配布しているため、Go は不要です。

アップグレードは `gh extension upgrade sync`、バージョンを指定してインストールするには `gh extension install him0/gh-sync --pin v0.5.0` を実行します。

## 使い方

git リポジトリの中で `gh sync` を実行します。

### 動作

1. **main remote を決めます。** `--remote` で指定した remote、無ければ `upstream`、`github`、`origin` のうち最初に見つかったもの、どれも無ければ最初の remote を使います。fork に `upstream` を追加している場合は、親リポジトリと同期します。
2. `git fetch --prune` で **その remote を fetch します。** ローカルブランチが追跡しているほかの remote(fork の `origin` など)も一緒に、並列で fetch します。1 つずつ fetch したいときは、git の `fetch.parallel` を `1` に設定してください。fetch できなかった remote を追跡するブランチは、警告を出してスキップします。
3. [除外](#ブランチの除外)したものを除く **すべてのローカルブランチを** upstream と、upstream が無ければ main remote 上の同名のブランチと比較します。

| ローカルブランチ | gh-sync の動作 |
| --- | --- |
| 遅れている | fast-forward する |
| 先行している、または分岐している | 警告を出して残す |
| upstream が削除済みで、[マージ済み](#マージ済みのブランチ) | 削除する |
| upstream が削除済みだが、マージされていない | 警告を出して残す |
| upstream が無く、remote で削除済みで、[マージ済み](#マージ済みのブランチ)(`gh stack push` で push したものなど) | 削除する |
| 最新、または remote に対応するブランチが無い | 何もしない |

### マージ済みのブランチ

upstream が削除されたブランチは、次のいずれかに当てはまればマージ済みとみなします。

- 全コミットが main remote のデフォルトブランチに含まれる。
- 先頭が、マージ済み pull request の head か、その最後の 100 コミットのいずれかと一致する。squash や rebase でのマージ、GitHub の「Update branch」で pull request より遅れたブランチ、下位の pull request にマージされた stacked PR（下位もマージ済みの場合）がこれに当たります。
- 直線的な履歴を rebase した(その間にデフォルトブランチが進んでいても構いません)。pull request の head がデフォルトブランチに含まれ、ローカルにしかない各コミットが、変更内容・作者・メッセージの同じマージ済みのコミットと順番どおりに一致する必要があります。stacked PR の場合は、下位の pull request も merge commit でマージされている必要があります。

upstream が無く、main remote に同名のブランチも無いブランチは、上の 2 つ目と 3 つ目の条件でだけマージ済みとみなし、pull request はブランチ名で探します。さらに、デフォルトブランチに無いコミットを持ち、main remote の fetch refspec がその名前を含んでいる必要があります。そうでなければ、何も言わずに残します。こうしたブランチのほとんどは push されていないためです。

pull request は `gh api graphql` で確認します。対象は github.com、`*.ghe.com`、`GH_HOST`、`gh auth login` でログイン済みのホストだけです。確認できなかった場合、その結果が必要なブランチは残します。

### 安全性

- merge、rebase、強制更新、push は一切しません。すべてのコミットがマージ済みと確認できないブランチは残します。
- 削除されうるのは、upstream を git が prune した(`[gone]`)ブランチと、upstream が無く、自分のコミットがマージ済み pull request で説明がつくブランチだけです。upstream が無く自分のコミットも無いブランチは削除しません。
- 削除するブランチをチェックアウト中の場合は、先にデフォルトブランチへ切り替えます。
- [別の worktree](#別の-worktree) でチェックアウトされているブランチは更新しません。削除するのは `--remove-worktrees` を付けたときだけです。
- 更新するのは**ローカル**のブランチだけです。`upstream` と同期した fork を更新するには push してください(例: `git push origin main`)。

## オプション

| オプション | 説明 |
| --- | --- |
| `--dry-run` | ブランチも worktree も変更せずに、変更内容を表示する。fetch は実行する |
| `--verbose` | 実行した git・`gh` コマンドと、スキップしたブランチの note も stderr に表示する |
| `--remote=NAME` | `NAME` を main remote として使う |
| `--exclude=GLOB` | `GLOB` に一致するブランチには触れない。複数回指定可。[ブランチの除外](#ブランチの除外)を参照 |
| `--remove-worktrees` | 削除するブランチの worktree を削除してから、ブランチを削除する。ignore されているファイルも消える。[worktree の削除](#worktree-の削除)を参照 |
| `--color=WHEN` | `auto`(デフォルト)、`always`、`never` |
| `--version` | バージョンを表示する |
| `--help` | 使い方を表示する |

### ブランチの除外

除外したブランチは fast-forward も削除もされません。パターンは `--exclude` と git config の `gh-sync.exclude` から読み込み、すべてを適用します。

```sh
git config --add gh-sync.exclude 'wip/*'   # --global ですべてのリポジトリに適用
gh sync --exclude='wip/*' --exclude=tmp
```

パターンはブランチ名全体に対して Go の [`path.Match`](https://pkg.go.dev/path#Match) で照合するため、`*` は `/` に一致しません。

### 出力

変更内容は stdout に、警告・note・エラー・`--verbose` の出力は stderr に出します。終了ステータスが `1` になるのは、実行できなかったときと、更新・削除・fetch に失敗したときだけで、スキップしたブランチは含みません。[`NO_COLOR`](https://no-color.org) で色を無効にできます。

## 別の worktree

別の worktree でチェックアウトされているブランチは、git が移動も削除も拒否します。gh-sync はそのブランチをスキップし、最後にまとめて報告します。

```console
warning: 2 merged branches are still checked out in other worktrees; not deleted:
  feature/a      .claude/worktrees/eager-wiggling-moonbeam
  feature/long   /home/me/elsewhere/wt
hint: remove a worktree with `git worktree remove <path>`, or run `gh sync --remove-worktrees` to remove the clean ones
note: 3 branches checked out in other worktrees are behind their upstream; not updated
```

note は fast-forward するはずだったブランチの数です(`--verbose` で一覧も表示)。更新するには、その worktree で `git pull --ff-only` を実行してください。

### worktree の削除

`--remove-worktrees` を付けるか、`git config gh-sync.removeWorktrees true` を設定すると、削除するブランチの worktree を `git worktree remove`(`--force` なし)で削除してから、ブランチを削除します。デフォルトで無効なのは、次の二つを防げないためです。

- **ignore されているファイルは確認なしに削除されます。** git が拒否するのは変更済みまたは未追跡のファイルがある場合だけなので、worktree にある ignore 対象の `.env` やビルド成果物は失われます。
- **その worktree でシェルやエージェントのセッションが動いているかどうかは、gh-sync には分かりません。** 動いていれば、作業ディレクトリが無くなります。

git が削除を拒否した worktree(変更済み・未追跡のファイルがある、ロックされているなど)は、警告を出してブランチとともに残します。main worktree は削除しません。`--remove-worktrees=false` で、その実行だけ設定を無効にできます。

## トラブルシューティング

**`could not determine default branch`**
main remote に使える `HEAD`、`main`、`master` がありません。`git remote set-head <remote> --auto` で設定してください。

**`warning: couldn't fast-forward '<name>'`**
チェックアウト中のブランチのローカルの変更が上書きされてしまいます。commit か stash をしてから、もう一度 `gh sync` を実行してください。

**`warning: '<name>' upstream config is broken; skipping`**
`branch.<name>.merge` が無いか、不正です。`git branch --set-upstream-to=<remote>/<branch> <name>` で直してください。

**`warning: couldn't look up merged pull requests: <reason>`**
`gh` が未認証か、remote が GitHub 上に無いか、API が失敗またはタイムアウトしました。確認できるようになるまで、コミットがデフォルトブランチに含まれないブランチは残します。`gh auth status` を確認してください。GitHub Enterprise Server の場合は、`gh auth login --hostname <host>` でログインするか、`GH_HOST` を設定してください。

バグを報告するときは、`gh sync --version` と `gh sync --verbose` の出力を添えてください。

## 開発

ツールのバージョンとタスクは [mise](https://mise.jdx.dev/) で管理しています。

```bash
mise run build   # ./gh-sync をビルドする
mise run test    # go test ./...
mise run lint    # go vet、gofmt のチェック、golangci-lint
```

`v*` タグを push するとリリースが公開されます。開発上の決まりは [CLAUDE.md](CLAUDE.md) を参照してください。

## ライセンス

[MIT](LICENSE)
