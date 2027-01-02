# Hakoniwa（箱庭）設計書 v3

ステータス：統合版 v3.0（2027-01-02）／検討：クロ・アカ・シロ
旧版の詳細設計は [archive/DESIGN-v2-full.md](archive/DESIGN-v2-full.md) に保存してある（現行の仕様ではない）。本書は要点だけの短い版。
改訂の流れ：v1 で DB と agent-sandbox と Azure 前提を外し、外部セッション前提にした。v2 で状態レコード・ensure の意味論・再構築・ガードレールを詰めた。v3 は形態の変更：**本体は Go ライブラリとし、永続化などを interface で外から差し替え可能にする**。バイナリはライブラリの薄いラッパーとして同梱する。

---

## 1. Hakoniwa とは何か

エージェント向けの simple な sandbox 基盤。中核は1つだけ：**ephemeral な sandbox＋ターン境界での FS checkpoint 世代管理**。

- セッションは Hakoniwa が所有しない。呼び出し側システムが ID とライフサイクルを持ち、Hakoniwa は「外部セッション ID → sandbox Pod＋世代ストレージ」の対応付けと操作だけを提供する。
- 隔離は Kata Containers（RuntimeClass）、実行基盤は Kubernetes、保存先は S3互換オブジェクトストレージを前提とする。クラウド固有サービスには依存しない。

### 形態：ライブラリ本体＋バイナリ同梱

| 形                           | 向いている使い方                                                                                |
| ---------------------------- | ----------------------------------------------------------------------------------------------- |
| **Go ライブラリ（本体）**    | 呼び出し側が Go の場合。プロセスに組み込み、REST を介さず直接呼ぶ。テストにも組み込みやすい     |
| バイナリ（`hakoniwa serve`） | 呼び出し側が Go でない場合、独立デプロイしたい場合。ライブラリを REST で公開するだけの薄い main |

コアのロジックは1つだけ持ち、バイナリはその公開方法の1つとする。二重実装はしない。

## 2. Interface で切る部分

差し替え可能にするのは、利用側の事情で変わる3点だけ。それ以外（checkpoint プロトコル、世代の意味論、Pod 内エージェント）はコアに固定する。

```go
// セッション状態と世代メタデータの永続化。「DB が要るか」はここを誰が実装するかで決まる。
type StateStore interface {
    LoadState(ctx, ns, id string) (*SessionRecord, error)          // ErrNotFound
    AppendState(ctx, ns, id string, rec *SessionRecord) error      // 条件付き作成。ErrConflict
    ListGenerations(ctx, ns, id string) ([]*Manifest, error)
    CommitGeneration(ctx, ns, id string, m *Manifest) error        // 条件付き作成。ErrConflict
    DeleteSession(ctx, ns, id string) error
}

// 世代の中身（チャンク）の置き場。
type ObjectStore interface {
    PresignPut(ctx, key string, sha256 []byte, size int64, ttl time.Duration) (string, error)
    PresignGet(ctx, key string, ttl time.Duration) (string, error)
    Head(ctx, key string) (*ObjectInfo, error)
    Delete(ctx, key string) error
}

// sandbox の実体。Pod の作成・削除と、Pod 内エージェントへの到達手段。
type Runtime interface {
    CreateSandbox(ctx, spec SandboxSpec) (*SandboxRef, error)
    DeleteSandbox(ctx, ref *SandboxRef) error
    ListSandboxes(ctx) ([]*SandboxRef, error)
}
```

### 既定実装（同梱するプリセット）

| Interface   | 既定実装                                                                                                                   | 代替                                                                                 |
| ----------- | -------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------ |
| StateStore  | **オブジェクトストレージ実装**（世代マニフェスト＋状態レコード `state/<rev>.json`。条件付き作成がコミットになる。DB なし） | 利用側の DB（PostgreSQL 等）、SQLite、etcd など。HA 化したくなったらここを差し替える |
| ObjectStore | S3互換ストレージ                                                                                                           | 実質これ一択（presigned URL とチェックサム署名が前提）                               |
| Runtime     | Kubernetes の素の Pod（Kata）                                                                                              | ローカル開発用に runc Pod。将来の agent-sandbox 実装                                 |

ポイント：**「DB が必要か」は Hakoniwa が決めることではなく、StateStore を誰が実装するかで決まる**。既定は DB なしで動き、必要になった利用側だけが自分の DB を刺す。

## 3. コア仕様（要点）

### 識別子と命名

- `namespace`＝呼び出し側システム（認証から決定）。`session_id`＝呼び出し側が決める外部識別子（`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`、大小文字区別あり、`..` 不可）。ID に個人情報・秘密を入れないことは呼び出し側の契約。
- Pod 名と対応付けは決定的導出：`session_key = SHA-256(namespace + "/" + id)` の先頭32桁（128bit）、Pod 名は `hk-<session_key>-e<epoch>`。sandbox の Pod ラベルは `hakoniwa.io/session-key` と `hakoniwa.io/instance`（導入単位の ID）のみで、epoch と namespace はアノテーションに置く。生 ID はどこにも載せない。
- ストレージプレフィックスは `<namespace>/s-<session_id>/`。世代の中身は `gens/<gen>-<op_id>.<番号>`（チャンク。複数の世代が共有する）、そのコミット記録はマニフェスト `gens/<gen>.json`。
- Hakoniwa が発行する ID（`op_id`、`exec_id`、`incarnation`）は UUIDv7（`op_`／`exec_` の接頭辞付き。呼び出し側が指定する `exec_id` は任意の形式）。時刻順に並ぶのはログを読むためで、順序の正は番号とする。`gen`／`rev`／`epoch` は連番のままにする：同じ番号への条件付き作成が競合することが、二重の書き手の検出そのものだからである。
- バケット直下の `_hakoniwa/instance.json` に導入単位の ID を置く。初回起動時に条件付き作成し、以後は設定と食い違えば起動しない。自分の ID のラベルを持つ Pod だけを照合・削除の対象にする。

### 世代と head

- checkpoint は変更分だけの tar+zstd（レイヤー）を積み重ねる。世代のコミット＝必要なレイヤーをすべて列挙したマニフェストの条件付き作成（片方だけ成功する）。設計は [DESIGN-layers.md](DESIGN-layers.md)。
- head は状態レコードの `head_base {gen, max_gen}` とマニフェスト集合から決まる（restore で head を戻しても壊れない式。詳細は [v2 §3.3](archive/DESIGN-v2-full.md)）。
- epoch は「先に状態レコードへ記録してから使う」。Pod が複数残っても正は `epoch_active` の Pod だけ。

### 操作の意味論

- **ensure は起こす**（SUSPENDED でも、未保存の変更を失っていない＝clean な場合だけ）。**exec は起こさない**。損失の可能性がある復帰は明示 restore のみで、その呼び出し自体が承認になる。
- SUSPENDED への exec は `409` を返し、`reason` と `clean` と `head_gen` を含める。呼び出し側は「寝ていただけ」か「作業が消えた」かを区別できる。
- destroy 済み ID への ensure は既定で `409` 拒否。再接続は明示指定時のみ（別タスクのデータ混入を防ぐ）。
- ensure で spec（template/env）が既存と食い違えば `409 spec_conflict`。サイレントな相乗りはしない。
- **stateless turn**：exec をまたいでユーザープロセスを生存させない（exec 終了時に全停止）。これが checkpoint の静止前提になる。

### checkpoint 手順（圧縮）

ロック → 静止確認 → agent が変更の有無を判定し（exec の有無からは推測しない）、変更分の tar.zst をローカルで確定し、チャンクごとの sha256 とサイズを報告 → coordinator が内容（sha256＋長さ）を署名に含めた presigned PUT URL を発行 → アップロード（ストレージ側がサイズとハッシュを強制検証）→ HeadObject で確認 → マニフェスト作成＝コミット。

コミットは coordinator だけが行う。旧 Pod や二重起動した coordinator が書けるのは未参照のチャンクだけで、世代は汚れない。バイナリ形態では k8s Lease で単一性を担保する（ライブラリ形態では、同一 StateStore に対する書き手が1つになるよう利用側が保証するか、同じ Lease 相当を使う）。

### restore

常に新しい Pod に展開して差し替える。切替のコミットは状態レコードへの `epoch_active` と `head_base` の記録（W2）。失敗時は W2 前なら元のまま、W2 後なら新 Pod が正。展開時は tar slip（対象外パス・symlink 経由の書き込み）を拒否する。

注記：`keep_current: true` の restore が pre_restore のコミット後（W2 前）に失敗した場合、Pod は元のままだが head は pre_restore 世代に進む。再試行では `"head"` ではなく明示の世代番号を指定すること。

### pod_lost と clean

pod_lost の `clean` は「head 確定後に開始された exec がなければ true」と定義する。coordinator の再起動を挟むとこの情報は取れないため、その場合は常に false にする。保守側の倒し方として意図的なもの。

### 孤立 Pod

状態レコードのない Pod は、初回検出から10分保留してから削除する（検出時刻はメモリのみ）。孤立 Pod が5個以上かつ全 Pod の過半数なら、バケットの設定ミスを疑い、その回の Pod の自動削除をすべて止めてエラーログを出す。

### session shared の後始末（snapshot の GC 以外は shared_volume 有効時のみ）

- `/shared/session` の実体は共有ボリュームの `sessions/<session_key>/<incarnation>/shared`。再作成したセッションは常に空から始まる。
- destroy は終了を記録する**前に** `_hakoniwa/pending-sweeps/<namespace>/<session_key>/<incarnation>.json` を作る。直後に落ちても dir の存在を忘れない。
- 掃除の対象は、pending の incarnation が現行と一致しないもの（purge 済み、または再作成済み）だけ。保持期間中は再接続できるので触らない。incarnation は再利用されないため、一度対象になったものが戻ることはない。その incarnation をマウントした Pod が残っている間も待つ。
- janitor（namespace ごとに1個の Pod）が archive 化とアップロードを行い、coordinator が検証してメタデータ `.json` を書く。**`.json` が snapshot のコミット**であり、削除は必ずその後。`.json` がある pending の再試行は snapshot を作り直さず、検証と削除だけを行う（途中まで消えた dir で正しい snapshot を潰さないため）。
- janitor は対象の `shared` を1つずつ subPath で直接マウントする（1 Pod あたり最大50個）。セッション Pod と同じ形なので、kubelet が作った親ディレクトリを janitor の UID で辿る必要がなく、対象外のディレクトリも見えない。マウントポイント自身は消せないため、削除するのは中身だけで、空の `<incarnation>/shared` は残る。
- archive のパスは試行ごとに固有（`<incarnation>-<op_id>.tar.zst`）で、確定したものは `.json` の `archive_path` が指す。アップロード前に何も消さないので、旧リーダーの遅延した操作が新リーダーの snapshot を壊すことはない。`.json` の作成が競合し、`op_id` が自分のものでなければ、他の書き手がいるとみなして停止する（fence）。
- 失敗は試行ごとのオブジェクトで数え、上限超過かサイズ超過で dead-letter にする。インフラ側の失敗（janitor の起動失敗、共有ボリュームの EIO / EREMOTEIO / ESTALE など）は数えず、次の掃除でやり直す。snapshot は `_hakoniwa/shared-snapshots/` に置き、保持期限を過ぎたら `.json`、`.tar.zst` の順に消す。`.json` のない archive は未コミットのゴミとして24h後に消す。この GC は ObjectStore だけに依存し、shared_volume が無効でも動く。
- janitor の Pod 名は namespace ごとに固定だが、epoch とトークンは起動ごとに一意。停止時に消すのは自分が起動した Pod だけ。
- このために必要な操作（`_hakoniwa/` 配下のレコード作成・読み取り、janitor の作成・列挙）は3つの interface に含めず、有効時だけ実装側に要求する。

### 信頼モデル

- 隔離境界は Pod 単位（Kata VM）。sidecar は同じ VM の同居人であり信頼しない。sidecar はクラウド資格情報を持たず、操作ごとの単一オブジェクト presigned URL だけを使う。
- Pod への内部通信は Pod ごとトークン（coordinator のシークレットから HMAC 導出）で認証する。Pod IP の再利用による誤通信を防ぐ。
- NetworkPolicy：sandbox 同士は拒否、ingress は coordinator のみ、egress はストレージと許可宛先のみ。IMDS（169.254.0.0/16）と k8s API への egress は明示拒否。

## 4. API

ライブラリは Go のメソッド群として、バイナリは同じ面を REST で公開する。

| 操作       | REST                                            | 意味                                                          |
| ---------- | ----------------------------------------------- | ------------------------------------------------------------- |
| ensure     | `PUT /v1/sessions/{id}`                         | 冪等。作成・再開・現状返却。応答に `outcome` と `incarnation` |
| 状態照会   | `GET /v1/sessions/{id}`                         | 副作用なし                                                    |
| 一覧       | `GET /v1/sessions`                              | phase で絞れる                                                |
| destroy    | `DELETE /v1/sessions/{id}?retain_seconds=`      | Pod 解放。データ保持は指定期間（上限7日）、0 で即時削除       |
| exec       | `POST /v1/sessions/{id}/exec`                   | `exec_id` 指定で冪等。結果は hk-agent が直近32件を保持        |
| exec 結果  | `GET /v1/sessions/{id}/execs/{exec_id}`         | 実行中はそこまでの出力                                        |
| exec 中断  | `POST /v1/sessions/{id}/execs/{exec_id}/cancel` | 終了済みなら元の結果のまま                                    |
| checkpoint | `POST /v1/sessions/{id}/checkpoints`            | 変更なしなら `unchanged`                                      |
| 世代一覧   | `GET /v1/sessions/{id}/generations`             |                                                               |
| restore    | `POST /v1/sessions/{id}/restore`                | `gen`（数値／`"head"`／`0`）、`keep_current`                  |

時間のかかる操作は `wait_seconds`（1〜60、既定 60）まで待ち、終わらなければ `202`＋現在の状態を返す。続きは GET の `current_op`／`last_op`（exec は `exec_id`）で追う。`stdin`／`stdout`／`stderr` は base64。

Pod 内の内部 API（hk-agent :7071）はライブラリの内部実装であり、契約にしない。

## 5. ガードレール（Hakoniwa 側に残す上限）

ライフサイクルは外に渡しても、資源の上限は Hakoniwa が持つ。数値はすべて設定可能で、契約なのは「上限があり超過は 429」の形だけ。

- セッション単位：checkpoint 対象 16 GiB（暴走・細工対策としてファイル数も 100 万まで）、世代 50 個かつ総量 50 GiB、exec 同時1本、Pod 連続稼働 24h（＋`activeDeadlineSeconds` 25h の自滅）、idle 回収 既定30分
- namespace 単位：稼働 Pod 20、保存セッション 1,000、保存総容量 500 GiB、作成 30/分
- 放置セッション：SUSPENDED のまま30日で自動破棄（予定は `abandon_at` で返す）。上限到達時に既存セッションを勝手に消して空きは作らない
- 削除の実務は sweeper が状態レコードを見て行う。ストレージのライフサイクルルールは未完了マルチパート掃除などの最終防波堤に限る

## 6. 固定する契約／変えてよいもの

固定：API の面と意味論（ensure は起こす、exec は起こさない、損失を伴う復帰は明示 restore、stateless turn、destroy 済みは再接続しない）、ID の文字種、プレフィックスとマニフェスト形式（`hakoniwa.manifest/v1`、中身は `layers` の各チャンクの `path` から引く）、tar+zstd 形式。API のフィールド追加は互換、削除と意味変更は新バージョン。

保存する文書（マニフェスト、状態レコード）は JSON のまま厳格に扱う。書き込み前と読み込み後の両方で `Validate` を通し、保存場所（namespace、ID、番号）との一致も確かめる。未知のフィールドは無視せずエラーにする：将来の版が足したフィールドを古い版が読み飛ばすと、文書の意味を取り違えてデータを失いかねないためである。したがって保存形式へのフィールド追加は古い版とは互換でない。

変えてよい：Pod 名・ハッシュ長・epoch の扱い、状態レコードの配置と形式（coordinator 自身は旧形式を読めること）、内部 API、上限の数値、Interface の既定実装の差し替え。

## 7. 実装前に確認すること

1. 対象ストレージで、条件付き作成（`If-None-Match: *`）が同時作成時に片方だけ成功することと、作成直後の読み取りの強い整合性。崩れるプロバイダは非対応とする
2. presigned PUT への sha256・Content-Length の署名対応（未対応なら検出への格下げを明記）
3. Kata の実測：1万ファイル／200 MB の tar 作成・展開時間、コールドスタート、ノード密度
4. ワークスペース前提：想定サイズと `node_modules` 等を含めるか（推奨：含める、上限 16 GiB で調整）

## 8. やらないこと（v1）

fork、メモリスナップショット/CRIU、rootfs 全体の checkpoint、インバウンド公開、GPU、同時複数 exec、セッションをまたぐ dedup、ストレージ階層移動、独自 CRD、coordinator の HA（待機系）。認証は API キー（namespace あたり2本まで、OIDC は後付け可）。
