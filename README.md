# Hakoniwa（箱庭）

AI エージェントに「区切られた小さな世界」を渡すための、シンプルな sandbox 基盤です。中核は **ephemeral な sandbox とターン境界でのファイルシステム checkpoint 世代管理** だけに絞っています。

> Pre-alpha: 基本機能は揃っていますが、API や仕様は変更される可能性があります。

## Hakoniwa の考え

- **中核は 1 つだけ**: ephemeral な sandbox の実行と、ターン境界での FS checkpoint 世代管理に徹する。
- **セッション非所有**: セッション ID とライフサイクルは呼び出し側システムが所有する。Hakoniwa は「外部セッション ID → sandbox Pod ＋ 世代ストレージ」の対応付けと操作だけを提供する。
- **Go ライブラリが本体**: `hakoniwa serve`（`hakoniwa-server`）は同じ操作を REST で公開する薄いラッパーであり、二重実装はしない。
- **実行基盤と隔離の分離**: 実行基盤は Kubernetes の素の Pod、隔離は Kata Containers（RuntimeClass）。隔離レイヤーはストレージ設計と直交する。
- **S3 互換ストレージのみ**: 保存先は S3 互換オブジェクトストレージ。DB は必須にせず、クラウド固有サービスにも依存しない。
- **独立したアーカイブ形式**: tar+zstd によるアーカイブ処理は独立した Go モジュール [archive/](archive/README.md)（`github.com/illumination-k/hakoniwa/archive`）として切り出している。
- **独立した保存処理**: 静止・差分・転送・復元は [workspace/](workspace/workspace.go)（`github.com/illumination-k/hakoniwa/workspace`）として切り出している。exec も HTTP API も知らず、`hk-agent` はこれに両者を足したもの。

### 契約の要点

- `Ensure` は起こす、`Exec` は起こさない。
- 変更を失う可能性のある復帰は、明示的な `Restore` だけで行う。
- **Stateless turn**: `Exec` をまたいでプロセスを生存させない。これが checkpoint の静止前提になる。
- `Destroy` 済みの ID に暗黙で再接続しない。
- 世代は「完成しているか、存在しないか」の二択。コミットはマニフェストの条件付き作成で行う。
- 世代には変更分だけを保存し、残りは前の世代と共有する。共有しているデータが壊れると、それを使う世代はすべて復元できない。
- 秘密に見えるファイル（`.env`、鍵ファイルなど）は checkpoint に含めない。

## 3層モデル（L1 / L2 / L3）

Hakoniwa は 3 層モデルを前提に設計しています。**Hakoniwa 自身が担うのは主に L2** であり、L1 と L3 は呼び出し側システムとの境界として Hakoniwa が前提し、支える層です（L1 の main や L3 のマージ主体を Hakoniwa が実装するわけではありません）。

```mermaid
flowchart TB
  subgraph L1["L1: ユーザー層（呼び出し側 / main・長命・単一書き手）"]
    main["調停・成果の昇格・memory マージ適用"]
  end

  subgraph L2["L2: セッション層（Hakoniwa・短命・並列 1..N）"]
    s1["Session 1（/workspace: ephemeral）"]
    s2["Session N（/workspace: ephemeral）"]
  end

  subgraph L3["L3: 記憶・世代層（オブジェクトストレージ・不変世代）"]
    gen["checkpoint 世代 / memory 正本"]
  end

  main -->|"Ensure / Exec / Checkpoint"| s1
  main -->|"並列タスク発行"| s2
  gen -->|"開始時に配布・復元"| s1
  s1 -->|"ターン境界で世代を返却"| gen
  gen -->|"回収・直列マージして次世代へ"| main
  s1 -.->|"受け渡し（/shared/session → 昇格）"| main
```

### L1: ユーザー層（長命・単一書き手）

呼び出し側システム（main）が担う層です。ユーザー全体の home に相当する領域を持ち、タスクの発行・結果の回収といった調停、セッション成果の昇格、memory のマージ適用を行います。後述の `user shared` に対する唯一の書き手でもあります。

### L2: セッション層（短命・並列 1..N）

Hakoniwa が提供する sandbox セッションの層です。各セッションは独立して並列稼働（1..N）し、作業場 `/workspace` は ephemeral（`emptyDir`）として用意されます。作業はすべて `/workspace` 内で行い、セッション同士は互いに干渉しません。

```text
Ensure（作成／再開）
  └─▶ Exec（複数回・stateless turn）
        └─▶ Checkpoint（ターン境界で /workspace を世代保存）
              ├─▶ 次のターン（Exec → Checkpoint ...）
              ├─▶ Suspend（idle 停止） ──▶ Resume（次回の Ensure で最新世代から再開）
              ├─▶ Restore（指定世代から新 sandbox で明示復帰）
              └─▶ Destroy（終了・保持期間後に削除）
```

### L3: 記憶・世代層（世代管理・配布型）

checkpoint 世代と memory の置き場です。オブジェクトストレージ上の不変な世代を正本とし、世代を切り出して配り、積み上げ、統合する版管理のモデルで扱います。

```text
最新世代を RO で展開（開始時）
  └─▶ セッションで作業（正本は直接書き換えない）
        └─▶ 終了時に世代・差分として返却
              └─▶ L1 が直列に適用・マージして次世代を確定
```

## 共有領域と権限マトリクス

`shared_volume: on` を有効にすると、`/workspace` に加えて受け渡し専用の `/shared`（RWX PVC）がマウントされます。

- **`/workspace`（ephemeral）**: 作業の場。checkpoint 対象であり、Hakoniwa の整合性保証はすべてここに閉じる。
- **`/shared`（RWX PVC）**: 受け渡しの置き場であり、**checkpoint 対象外**。世代に残したいファイルは `/workspace` にコピーして初めて保存対象になる。境界はコピーであり、それが同期点になる。

| 領域             | sandbox 内パス    | L1（呼び出し側） | L2（セッション） | checkpoint 対象 |
| ---------------- | ----------------- | ---------------- | ---------------- | --------------- |
| 作業場           | `/workspace`      | —                | RW               | 対象            |
| `user shared`    | `/shared/user`    | RW               | R                | 対象外          |
| `session shared` | `/shared/session` | R                | RW               | 対象外          |

各共有領域の書き手は持ち主の層だけであり、単一書き手がマウント権限で強制されます。L1 は `session shared` に書き込めないため、稼働中セッションの足場を上から踏む事故が起きません。

### 昇格 flow

成果の昇格は「読み手がコピーする」で統一します。

```text
L2 が成果を /shared/session に置く
  └─▶ L1 が session shared から読む
        └─▶ L1 が user shared（/shared/user）へコピーして昇格（全体の資産になる）
```

### `session shared` の後始末

`session shared` の実体は共有ボリュームの `sessions/<session key>/<incarnation>/shared` です。この `subPath` は、セッションを返す REST API では `shared_subpath`、Go では `Session.SharedSubPath` で取得できます。データ削除後に同じ ID で作り直したセッションは別の incarnation になり、空のディレクトリから始まるので、値は使い回さず取得し直してください。

`Destroy` はディレクトリには触れず、後始末が必要なことだけを最初に記録します。サーバーは `shared_sweep_interval` ごとに、incarnation がもう存在しないディレクトリ（purge 済み、または再作成済み）を探します。**保持期間中で再接続できるセッションのディレクトリは消しません。** 見つかった namespace ごとに janitor の Pod（`hk-janitor-<hash>`、ラベル `hakoniwa.io/role=janitor`）を起動し、次の順に処理します。

1. janitor が `SecretsPatterns` を適用してディレクトリをアーカイブし、アップロードする。
2. サーバーが保存結果を検証し、メタデータを書く。これが snapshot のコミットになる。
3. その後で初めて、janitor がディレクトリの中身を消す。空のディレクトリは残る。

snapshot はバケットの `_hakoniwa/shared-snapshots/<namespace>/<session key>/` にあります。`<incarnation>.json` がメタデータで、その `archive_path` が有効なアーカイブを指します。`/shared/user` は何も消しません。

| 設定                             | 既定値 | 意味                                                                                             |
| -------------------------------- | ------ | ------------------------------------------------------------------------------------------------ |
| `shared_sweep_interval`          | `1h`   | `0` で janitor を止める。ディレクトリは残るが、snapshot の期限切れは処理する                     |
| `shared_snapshot_retention_days` | 30     | snapshot の保持日数。1 以上                                                                      |
| `shared_snapshot_max_bytes`      | 2 GiB  | 圧縮前のサイズ上限。超えたディレクトリは処理を諦める。ノードにこの分の空き容量が要る             |
| `shared_sweep_parallel`          | 2      | 同時に処理する namespace の数                                                                    |
| `shared_sweep_max_attempts`      | 5      | この回数失敗したディレクトリは諦める。共有ボリュームの I/O エラーと janitor の起動失敗は数えない |

- **秘密はファイル名でしか判定しません。** 別名のファイルに書かれた秘密は snapshot に入るので、バケット側で暗号化してください。
- ノードごと切り離された sandbox は、Pod の強制削除後も書き込むことがあります。その内容は snapshot に入らない可能性があります。
- Azure では内容を検証できないため、削除前に確認するのはサイズだけです。
- `shared_volume: off` ではディレクトリの後始末はしませんが、既存の snapshot の期限切れは処理します。
- incarnation がパスに入る前のディレクトリ（`sessions/<session key>/shared`）は、もう使われず、janitor も消しません。当時のセッションは、次の sandbox から空の `/shared/session` になります。

**snapshot を `tar` で展開しないでください。** 中身を決めたのはセッションなので、symlink 経由で展開先の外に書き込まれるおそれがあります。SHA-256 をメタデータと照合してから、空のディレクトリに対して `archive.Extract` を `archive.Options{Root: "shared", MaxBytes: ..., MaxFiles: ...}` で使ってください。symlink は元のまま復元されるので、辿らないでください。

#### 諦めたディレクトリ

サイズ超過か失敗回数の上限で諦めると、`shared directory is given up` とログに出ます。状況は `_hakoniwa/pending-sweeps/<namespace>/<session key>/` で確認できます。

| オブジェクト                     | 意味                                         |
| -------------------------------- | -------------------------------------------- |
| `<incarnation>.json`             | incarnation がなくなったら後始末が必要       |
| `<incarnation>/attempt-….json`   | 1 回分の失敗。`error` に理由がある           |
| `<incarnation>/dead-letter.json` | 諦めた記録。`error` に最後の失敗の理由がある |

- **再試行させる**: `<incarnation>/` 以下をすべて消す。`<incarnation>.json` は残す。
- **snapshot なしで消す**: 先に `GET /v1/sessions/{id}`（ID は `<incarnation>.json` の `session_id`）が 404 か、別の `incarnation` を返すことを確かめる。`DESTROYED` はまだ再接続できるので対象外。次に、PVC `hk-user-<namespace>` をマウントした UID 1000 の Pod で `sessions/<session key>/<incarnation>` を消す。最後に、バケットの `<incarnation>/` 以下、`<incarnation>.json` の順に消す。

## 操作（API）

Go ライブラリの `hakoniwa.Manager` が全操作を提供します。`hakoniwa serve` は同じ操作をそのまま REST で公開します。

| `hakoniwa.Manager` | REST (`hakoniwa serve`)                      | 概要                                                 |
| ------------------ | -------------------------------------------- | ---------------------------------------------------- |
| `Ensure`           | `PUT /v1/sessions/{id}`                      | セッションを作成、または最新世代から再開する         |
| `Get`              | `GET /v1/sessions/{id}`                      | セッションの状態を取得する                           |
| `List`             | `GET /v1/sessions`                           | セッション一覧を取得する                             |
| `Exec`             | `POST /v1/sessions/{id}/exec`                | コマンドを実行する（停止中のセッションは起こさない） |
| `GetExec`          | `GET /v1/sessions/{id}/execs/{exec}`         | 実行結果（実行中はそこまでの出力）を取得する         |
| `CancelExec`       | `POST /v1/sessions/{id}/execs/{exec}/cancel` | 実行中のコマンドを強制終了する                       |
| `Checkpoint`       | `POST /v1/sessions/{id}/checkpoints`         | `/workspace` の変更分を新しい世代として保存する      |
| `ListGenerations`  | `GET /v1/sessions/{id}/generations`          | コミット済み世代の一覧を取得する                     |
| `Restore`          | `POST /v1/sessions/{id}/restore`             | 指定世代から新しい sandbox を起動して復帰する        |
| `Destroy`          | `DELETE /v1/sessions/{id}`                   | セッションを終了し、保持期間後にデータを削除する     |

## デモ

[examples/agents](examples/agents) は 3 層モデルをそのまま画面にしたものです。main（L1）と会話すると、main が仕事を切り分け、sandbox を 1 つずつ持つセッション（L2）へ並行で任せます。どちらの中身も本物のコーディングエージェントです。各セッションはターンごとに checkpoint され、差分を見て任意の世代へ戻せます。

![main が API とフロントエンドを 2 つの sandbox に並行で任せ、期限を追加し、API だけ世代 1 に戻す（作業中は早送り）](docs/demo.webp)

```bash
kind create cluster
examples/agents/run.sh                                    # 必要なものは run.sh の冒頭を参照
examples/agents/run.sh -script examples/agents/demo.json  # モデルの応答だけ台本。コマンドは sandbox で実際に動く
```

Ctrl-C で終了すると、sandbox、デプロイしたもの、エージェントの会話履歴を削除します。クラスタは残ります。

エージェントは sandbox の外で、組み込みツールをすべて外して動きます。使えるのは MCP で渡す `delegate`（main）と `run`（セッション。sandbox 内での実行）だけなので、認証情報は sandbox に渡りません。

## 差し替え点（3 interface）

環境ごとの差分は 3 つの interface だけに閉じ込めています。それ以外（checkpoint 手順、世代の意味論、Pod 内エージェント `hk-agent`）はコアに固定しています。`Config.Shared`（`session shared` の後始末）だけは、`StateStore` と `Runtime` に追加のメソッドを要求します。既定実装はこれを備えています。

| Interface     | 役割                             | 既定実装                                                 |
| ------------- | -------------------------------- | -------------------------------------------------------- |
| `StateStore`  | セッション状態と世代メタデータ   | `statestore/objstate`（オブジェクトストレージ・DB なし） |
| `ObjectStore` | 世代の中身（変更分のアーカイブ） | `objectstore/s3`（S3 互換オブジェクトストレージ）        |
| `Runtime`     | sandbox の実体とエージェント接続 | `runtime/kube`（Kubernetes の素の Pod）                  |

自前で実装する場合は次を使います。

- **適合テスト**: 実装のテストから `Run` を呼ぶ。`StateStore` は `statestore/statetest`、`ObjectStore` は `objectstore/objecttest`、`objstate` に使わせるストレージは `statestore/objstate/buckettest`。
- **`runtime/agentboot`**: `Runtime` が `hk-agent` を起動するための環境変数と、起動完了の確認。

### 実行環境の前提

- **ノードのファイルシステム**: `/workspace` の実体（ノードの `/var/lib/kubelet`）は ext4 / xfs / tmpfs を前提とする。Btrfs は未保証、Kata の virtio-fs は未実測（[詳細](docs/DESIGN-layers.md#対象ノードのファイルシステム)）。
- **Azure Blob Storage**（`storage: azureblob`）: アップロードされた内容の SHA-256 を検証できず、確かめるのはサイズだけ。壊れた内容は復元時に初めて `ErrGenerationCorrupt` として分かり、それを共有する後続の世代も復元できない。セッションがまだ動いていれば、次の `Checkpoint` が全体を保存し直す。

## 使い方・開発

Go アプリケーションから `github.com/illumination-k/hakoniwa` の `hakoniwa.Manager` を直接組み込むのが基本です。Go 以外の言語から使う場合は、同じ操作を REST で提供する薄いラッパー `hakoniwa serve` を利用します。

ツールチェーンとタスクは [mise](https://mise.jdx.dev/) で管理しています。

```bash
mise install
mise run ci
```

詳細な設計とアーカイブ仕様は以下を参照してください。

- 設計ドキュメント: [docs/DESIGN.md](docs/DESIGN.md)
- 変更分だけを保存する仕組み: [docs/DESIGN-layers.md](docs/DESIGN-layers.md)
- アーカイブモジュール: [archive/README.md](archive/README.md)

## License

Apache License 2.0. See [LICENSE](LICENSE).
