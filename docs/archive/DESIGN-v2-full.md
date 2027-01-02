# Hakoniwa（箱庭）設計書 v2

> 旧版。現行の設計は [DESIGN.md](../DESIGN.md)、状態ごとの操作の結果は `states_test.go` を正とする。

ステータス：統合版 v2.0（2027-01-02）／検討：クロ（反論）・アカ（精緻化）・シロ（統合・裁定）
素材：brief.md、kuro-review.md、aka-design.md、brief-v2.md、kuro-review-v2.md、aka-design-v2.md
改訂履歴の要旨：v1.1 で DB と agent-sandbox を必須から外し、v1.2 で Azure 前提を外し（Kubernetes＋S3互換のみ）、v1.3 でセッションを外部前提にした。v2.0 はその方向性で3人が詰め直した統合版で、状態レコードの追加、ensure/wake の意味論、再構築手順、ガードレールを確定させた。

---

## 0. 要約

Hakoniwa はエージェント向けの simple な sandbox 基盤である。中核は1つだけ：**ephemeral な sandbox＋ターン境界での FS checkpoint 世代管理**。セッションの概念は Hakoniwa が所有せず、呼び出し側システムが ID とライフサイクルを持つ。Hakoniwa は「外部セッション ID → sandbox Pod＋世代ストレージ」の対応付けと操作だけを提供する部品である。

構成要素は3つだけ：coordinator（単一 Go バイナリ）、素の Pod（Kata Containers）、S3互換オブジェクトストレージ。DB、独自 CRD、agent-sandbox は使わない。

### 設計判断の一覧

| 論点                     | 決定                                                                                                                                                                                                        |
| ------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| セッションの所有権       | **呼び出し側**。ID は外部識別子、生成もライフサイクルも外。Hakoniwa の状態は「リソースの状態」であってセッションの論理状態ではない                                                                          |
| checkpoint エンジン      | **tar+zstd フルアーカイブ。1世代＝1オブジェクト**（restic は不採用。理由は §0.1）                                                                                                                           |
| checkpoint のタイミング  | **明示 API のみ**。例外は Hakoniwa 都合の停止時（idle 回収）のみ（§4.10）                                                                                                                                   |
| 世代のコミット           | **マニフェストオブジェクトの作成**（`If-None-Match: *`）。head は状態レコードの `head_base` とマニフェスト集合から決まる（§3.3）                                                                            |
| セッション状態の永続化   | **状態レコード `state/<rev>.json`**（追記型、最大 rev が正）。DB の代わりはこれと Pod ラベルとマニフェスト                                                                                                  |
| ゾンビ・split-brain 対策 | コミットは coordinator だけが行う／アーカイブキーに `op_id` を含める／presigned URL は内容の sha256 とサイズを署名に含める／k8s Lease で単一性を担保し、条件付き作成の 412 で二重書き手を検出したら自死する |
| 実行モデル               | **stateless turn**：exec をまたいでユーザープロセスを生存させない（§5.1）                                                                                                                                   |
| ensure / wake            | **ensure は起こす（損失がない場合のみ）。exec は起こさない**。損失の可能性がある復帰は明示 restore だけ（§4）                                                                                               |
| restore                  | 常に新しい Pod に展開して差し替え。切替のコミットは状態レコードへの記録（W2）                                                                                                                               |
| destroy 済み ID          | ensure は既定で **拒否（409）**。再接続は明示指定 `on_destroyed: "reattach"` のときだけ                                                                                                                     |
| ストレージクラス         | 標準クラス固定（階層移動なし）。削除は sweeper が状態を見て行い、ライフサイクルルールは未完了マルチパート掃除等の最終防波堤に限る                                                                           |
| 隔離                     | Kata 必須（本番）。runc は dev/CI 専用、フォールバックは禁止                                                                                                                                                |
| 資格情報の egress 注入   | v1 ではやらない                                                                                                                                                                                             |
| fork                     | v1 ではやらない。世代に `parent_gen` を持つだけで将来を塞がない                                                                                                                                             |

### 0.1 restic を採らなかった理由

- restic/kopia は世代間 dedup の代わりに、リポジトリの GC（forget/prune）運用、排他ロック、リポジトリ鍵の管理を持ち込む。オブジェクトストレージのライフサイクル削除と組み合わせると参照中 pack の削除でリポジトリ全体が壊れるため、削除は必ず自前 GC ワーカー経由になる。
- v1 の対象サイズ（対象ディレクトリ合計の上限 2 GiB、実務的には数百 MB 級）では tar+zstd フルで1〜数秒に収まり、dedup の旨みより「1世代＝1オブジェクト」の単純さ（単一オブジェクトの presigned URL、障害時に中身をそのまま検査できる）が勝る。
- 将来、数 GB 級の差分 checkpoint が必須要件になったら、その時点でセッション専用プレフィックスの kopia に切り替える。tar の独自差分チェーンは作らない。

---

## 1. なぜ自作するのか（代替案との比較）

| 代替案                                                    | 何が足りないか                                                                                                                                                                       |
| --------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Shadow Git（ワークスペースを隠し git でターン毎コミット） | Pod 内のロールバックだけなら最速で十分。しかしノード喪失・アイドル回収を跨げない（git ごと消える）。退避先としてオブジェクトストレージが別途必要になり、結局 checkpoint の問題に戻る |
| session PVC＋CSI VolumeSnapshot（先行設計の A 案）        | クラウドブロックボリューム（CSI）のノードあたりアタッチ本数上限とアタッチ遅延が、ノード高密度＋短い払い出し時間と衝突する                                                            |
| 既存 SaaS（E2B filesystem-only 等）                       | 自前の Kubernetes 上で動かす前提（データの置き場所、既存の制御プレーンとの統合）を満たさない                                                                                         |

自作が正当化される前提（設計目標。§11 の PoC で検証する）：

- 同時稼働 Pod：クラスタ全体で 200、ノードあたり数十の密度
- セッション払い出し：Pod 作成から Ready まで十数秒以内（コールドスタート）
- ワークスペース：1セッション上限 2 GiB（対象ディレクトリ合計）
- ロールバック粒度：任意の過去ターンの世代へ復元できること

この前提が崩れる（例：同時数十セッション止まり、Pod 生存中のやり直しだけでよい）なら、自作をやめて Shadow Git か PVC 案に切り替えるのが正しい。

---

## 2. アーキテクチャ

```
   呼び出し側システム（エージェント実行系など、複数可。namespace＝呼び出し側）
        │ HTTPS / JSON (REST, /v1) ＋ API キー
        ▼
┌──────────── ns: hakoniwa-system（信頼側）────────────┐
│  coordinator（単一プロセス、Go バイナリ）               │
│    - k8s Lease で単一性を担保（失ったら即終了）         │
│    - 公開 API、リソース状態機械（メモリが実行時の正本）  │
│    - Pod の作成・削除・watch（k8s API を直接）          │
│    - 操作ごとの presigned URL 発行（内容を署名）        │
│    - 世代コミット（マニフェスト作成）、状態レコード書込  │
│    - sweeper（idle 回収、期限切れ・孤立リソース掃除）    │
└──────────────────┬──────────────────┬─────────────────┘
                   │ k8s API          │ HTTP＋Pod トークン（NetworkPolicy で限定）
                   ▼                  ▼
                              ┌── ns: hakoniwa-sandboxes ──────────┐
                              │ Sandbox Pod ＝ Kata VM（隔離境界）   │
                              │  ┌ workload ──────────────────┐   │
                              │  │ hk-execd :7071 ＋ ユーザー   │   │
                              │  │ のツール群                   │   │
                              │  └──────────────────────────────┘   │
                              │  ┌ hk-ckpt sidecar ────────────┐   │
                              │  │ tar/zstd、:7070              │   │
                              │  │ クラウド資格情報は持たない    │   │
                              │  └──────────────────────────────┘   │
                              │  emptyDir "hk-data"（対象領域）     │
                              └──────────────────┬─────────────────┘
                                                 │ HTTPS＋単一オブジェクト presigned URL
                                                 ▼（ストレージエンドポイント）
                              オブジェクトストレージ（S3互換、標準クラス）
                                <namespace>/s-<session_id>/
                                  gens/<gen>-<op_id>.tar.zst  ← 世代アーカイブ
                                  gens/<gen>.json             ← マニフェスト＝世代のコミット
                                  state/<rev>.json            ← セッション状態レコード
```

| コンポーネント         | 置き場所                                   | 責務                                                                                                                                              | やらないこと                                                          |
| ---------------------- | ------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------- |
| coordinator            | hakoniwa-system（単一 Pod、Recreate 戦略） | 公開 API、状態機械、セッションごとの操作の直列化（プロセス内）、Pod のライフサイクル、presigned URL 発行、世代コミット、状態レコード書込、sweeper | ファイル転送の実体（presigned URL 経由で Pod が直接ストレージとやる） |
| hk-execd               | workload コンテナのエントリポイント        | exec の実行と結果保持（直近32件、Pod 生存中のみ）、exec 終了時のプロセスツリー全停止                                                              | checkpoint、資格情報の保持                                            |
| hk-ckpt（sidecar）     | 同じ Pod の2つ目のコンテナ                 | tar+zstd の作成（ローカルで確定させてから sha256 とサイズを報告）・展開。資格情報はリクエストごとに presigned URL を受け取り、保存しない          | 世代の採番、コミット                                                  |
| オブジェクトストレージ | S3互換 API、標準ストレージクラス           | 世代アーカイブ、マニフェスト、状態レコード（＝永続記録）の置き場                                                                                  | —                                                                     |

### 信頼モデル（重要）

- **Kata の隔離境界は Pod 単位（＝1 VM）**。workload と sidecar は同じゲストカーネルを共有する。sidecar は「メインコンテナから見える隣人」であり、信頼境界の内側ではない。
- したがって sidecar にクラウドのアクセスキーや広範な権限を**持たせない**。sidecar が使えるのは、coordinator が操作ごとに発行する「単一オブジェクト・短命・最小権限」の presigned URL だけ（checkpoint は PUT のみ、restore は GET のみ）。さらに PUT URL は内容の sha256 と Content-Length を署名に含めるため、URL が漏れても同じ内容しか書けない。
- Pod の中身はすべて信頼しない。整合性は coordinator 側（コミット権限の集中、マニフェストの sha256、復元時の検証）で保証する。
- Pod への内部通信は Pod ごとのトークンで認証する（§7）。Pod IP の再利用による誤通信を防ぐためである。

---

## 3. 命名とデータモデル（DB は持たない）

### 3.1 識別子と導出式

```
namespace   = [a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?        （1〜32文字。API キーから決定し、引数では受けない）
session_id  = ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$ かつ ".." を含まない（大小文字を区別、正規化しない）

digest      = lowercase_hex( SHA-256( UTF-8( namespace + "/" + session_id ) ) )   （64桁）
session_key = digest の先頭32桁（128 bit）

Pod 名        = "hk-" + session_key + "-e" + <epoch 10進>     （最長でも 63 文字に収まる）
プレフィックス = namespace + "/s-" + session_id + "/"          （列挙・削除は必ず末尾 "/" 付きで）
```

- **Pod ラベル・アノテーションに生 ID は載せない**（k8s ラベル値の上限63文字と衝突するためでもある）。ラベルは `hakoniwa.io/namespace`、`hakoniwa.io/session-key`、`hakoniwa.io/epoch`、`hakoniwa.io/instance`（導入単位の ID）のみ。生 ID との対応は状態レコード側が持つ。
- 無鍵ハッシュは匿名化ではなく露出の低減である（推測可能な ID は辞書で逆引きできる）。防御の本体は認証と namespace 分離。
- プレフィックスには生 ID が出る（確定した契約）。したがって **session_id に個人情報・秘密を入れない**ことは呼び出し側の契約とする。推測困難な高エントロピー ID（UUID/ULID 等）を推奨する。
- Pod 作成が `AlreadyExists` を返したら、既存 Pod の digest と op-id を確認する。両方一致すれば「作成応答を取りこぼした自分の Pod」として引き継ぐ。digest 一致・op-id 不一致ならその Pod に触れず epoch を発行し直す。digest 不一致はハッシュ衝突か改変として `500 name_collision` で停止し警報する（別名への自動退避はしない）。

### 3.2 状態の置き場所

書き手が coordinator 1プロセス（Lease で担保）だけなので、競合制御のための DB は要らない。

- **実行時の正本**：coordinator のメモリ。セッションごとの操作の直列化はプロセス内のロックで足りる。
- **永続記録**：オブジェクトストレージ上の2種類のオブジェクト。世代マニフェスト（§3.4）と状態レコード（§3.3）。
- **再構築**：coordinator の再起動時は Pod 一覧＋状態レコード＋マニフェストから状態を復元する（手順は §9）。Pod のないセッションはアクセス時にオンデマンドで読み込む（起動時に全件走査しない）。

### 3.3 状態レコード `state/<rev>.json`

セッションの「世代では表せない状態」を持つ、追記型のレコード。

```json
{
  "format": "hakoniwa.session/v1",
  "rev": 12,
  "namespace": "acme",
  "session_id": "thread-42",
  "incarnation": "b7c1…（データ系譜の識別子、ランダム128bit。完全削除後の再作成で変わる）",
  "phase": "ACTIVE",
  "reason": null,
  "clean": null,
  "epoch_issued": 3,
  "epoch_active": 3,
  "head_base": { "gen": 3, "max_gen": 7 },
  "spec": { "template": "default", "env": {} },
  "labels": {},
  "idle_timeout_seconds": 1800,
  "created_at": "…",
  "suspended_at": null,
  "destroyed_at": null,
  "retain_until": null,
  "op_id": "…",
  "writer": "<coordinator の識別子>"
}
```

- `phase` は `ACTIVE`／`SUSPENDED`／`DESTROYED`／`PURGING`。`clean` は「未保存の変更を失っていないと言えるか」（§4.1）。
- 書込は `state/<rev+1>.json` を `If-None-Match: *` で新規作成するだけ。**最大の rev を正とする**。条件付き操作は世代コミットと同種の1種類で済み、`If-Match` は使わない。
- 412 が返ったら既存オブジェクトを読んで `op_id` を照合する。一致すれば「応答を取りこぼした自分の書込」として成功扱い。不一致なら別の書き手がいるので、coordinator はプロセスを終了して再構築に入る（§9）。
- 書くタイミングは、起動開始、Pod 切替、停止、destroy、設定変更のときだけ。exec や checkpoint ごとには書かない。24h より古い旧 rev は sweeper が消す（最新は消さない）。

**head の式**（G＝マニフェストが存在する世代の集合）：

```
newer    = { g ∈ G | g > head_base.max_gen }
head     = newer が空でなければ max(newer)、空なら head_base.gen
next_gen = max( max(G), head_base.max_gen ) + 1     （G が空なら max(G) = 0）
```

初期値は `head_base = {gen: 0, max_gen: 0}`。g1〜g7 がある状態で g3 に restore すると `head_base = {gen: 3, max_gen: 7}` になり、head は3、次の checkpoint は g8（親は g3）になる。restore が head を動かしても、世代コミットは従来どおりマニフェスト作成の1回で済む。

**epoch の使い方**：epoch は先に記録してから使う。発行（`epoch_issued` を先に書く）→ Pod 作成・展開・検証 → 切替のコミット（`epoch_active` と `head_base` を1レコードで書く）→ 旧 Pod 削除。Pod が複数残っていても**正は `epoch_active` と一致する Pod だけ**で、最大 epoch の Pod ではない（展開途中かもしれない）。一度発行した epoch は失敗しても再利用しない。

### 3.4 ストレージのレイアウト

- バケットは全セッション共通で1つ、パブリックアクセス無効、標準ストレージクラス（階層移動はしない。低価格階層の最低保持期間と短い保持サイクルが衝突するため）。バージョニングは既定で無効（有効だと即時削除後も旧版が残る）。
- ライフサイクルルールの役割は最終防波堤に限る：未完了マルチパートの掃除と、絶対上限（例：作成から30日）を超えたオブジェクトの削除だけ。セッション単位の削除判断は sweeper が状態レコードを見て行う（ライフサイクルは「参照されているか」を判定できないため）。

```
<namespace>/s-<session_id>/
  gens/
    0000000003-<op_id>.tar.zst   # 世代アーカイブ（Write-Once）
    0000000003.json              # マニフェスト＝世代のコミット記録
    0000000007-<op_id>.tar.zst
    0000000007.json
  state/
    0000000001.json              # 状態レコード（最大 rev が正）
    0000000002.json
```

世代マニフェスト（`hakoniwa.manifest/v1`）：

```json
{
  "format": "hakoniwa.manifest/v1",
  "namespace": "acme",
  "session_id": "thread-42",
  "incarnation": "b7c1…",
  "gen": 7,
  "parent_gen": 3,
  "epoch": 2,
  "op_id": "op_01jh8m0c...",
  "kind": "manual",
  "label": null,
  "archive": {
    "path": "gens/0000000007-op_01jh8m0c....tar.zst",
    "sha256": "...",
    "bytes": 183500800
  },
  "content": {
    "roots": ["workspace", "home/.config", "home/.local/share"],
    "file_count": 4211,
    "excludes_applied": ["secrets", "caches"]
  },
  "created_at": "2027-01-02T03:04:05Z"
}
```

アーカイブは必ずマニフェストの `archive.path` から引く（ファイル名の規則は内部実装であり、契約にしない）。

### 3.5 メモリ上のセッション構造

主なフィールド：`id`（外部識別子）、`namespace`、`incarnation`、`state`（PROVISIONING/READY/SUSPENDED/DESTROYING/DESTROYED/FAILED は持たない。起動失敗は `SUSPENDED(start_failed)`）と `reason`、`clean`、`epoch_issued`／`epoch_active`、現在の Pod 名・UID・IP・トークン、`head_gen` と `next_gen`、`current_op`、`spec`（template、env、labels、idle_timeout）、`last_checkpoint_error`、`created_at`、`last_active_at`、`pod_deadline`、`abandon_at`、`retain_until`。

exec の結果は coordinator ではなく **hk-execd が保持**する（直近32件、Pod 生存中のみ）。coordinator のメモリは結果の保持で膨らまない。Pod が失われれば結果も失われる（仕様）。

---

## 4. API 仕様

共通：`/v1`、JSON。エラーは `{"error": {"code", "message", "retryable", "details"}}` に統一する。時間のかかる操作は `wait_seconds`（既定・上限 60）までブロックし、未完了なら `202`＋現在状態を返す。60秒で終わらない操作の経過は GET の `current_op`／`last_op` で追う。1セッションで同時に走る操作は1つで、競合は `409 session_busy`。

### 4.1 リソース状態機械と操作の意味論

Hakoniwa の状態はリソースの状態である：

```
（なし）─ensure─▶ PROVISIONING ─▶ READY ◀───────────────┐
                                    │ idle / pod_lost 等   │ ensure（clean な場合）/ restore
                                    ▼                     │
                                  SUSPENDED ──────────────┘
READY / SUSPENDED ─destroy─▶ DESTROYED ─保持期限─▶ PURGING ─▶（消滅）
```

`clean` は、head 世代の確定後に開始された exec がない（＝失われた変更がないと言える）場合に true。再起動などで判断できなければ false とする。

| 状態                 | ensure                                                                | exec                    | checkpoint | restore                                      |
| -------------------- | --------------------------------------------------------------------- | ----------------------- | ---------- | -------------------------------------------- |
| 未知                 | 作成                                                                  | 404                     | 404        | 404                                          |
| PROVISIONING         | 進行中の起動に合流                                                    | `409 session_busy`      | 同左       | 同左                                         |
| READY                | 200（アイドル時計を更新）                                             | 実行                    | 実行       | 実行                                         |
| READY・操作中        | 200（ロックを取らない）                                               | `409 session_busy`      | 同左       | 同左                                         |
| SUSPENDED・clean     | **head から起こす**                                                   | `409 session_suspended` | 同左       | 指定世代で起こす                             |
| SUSPENDED・not clean | **`409 rollback_required`**                                           | `409 session_suspended` | 同左       | 指定世代で起こす（呼ぶこと自体が損失の承認） |
| DESTROYED            | `409 session_destroyed`（`on_destroyed:"reattach"` 指定時のみ再接続） | `410`                   | `410`      | `410`                                        |
| PURGING              | `409 session_purging`                                                 | `410`                   | `410`      | `410`                                        |

- **exec は起こさない**。Pod 起動と展開の時間が exec に混ざり、失敗の原因が曖昧になるため。
- `409 session_suspended` と `409 rollback_required` の本文には `reason`、`clean`、`head_gen`、head の作成時刻を必須で含める。呼び出し側は `clean=true` のときだけ自動で ensure／restore でき、`clean=false` の巻き戻りは上位ロジックに通知できる。
- 標準の使い方：ターンごとに `ensure → exec（複数可）→ checkpoint`。READY への ensure はストレージも k8s も触らないので毎ターン呼べる。

### 4.2 エンドポイント一覧（v1 の最小面）

| メソッド | パス                                | 冪等性・備考                                                          |
| -------- | ----------------------------------- | --------------------------------------------------------------------- |
| PUT      | `/v1/sessions/{id}`                 | ensure（§4.3）                                                        |
| GET      | `/v1/sessions/{id}`                 | 状態照会（副作用なし）                                                |
| GET      | `/v1/sessions?phase=&cursor=`       | 一覧（呼び出し側が整理対象を探すため）                                |
| DELETE   | `/v1/sessions/{id}?retain_seconds=` | destroy。`retain_seconds=0` が即時削除                                |
| POST     | `/v1/sessions/{id}/exec`            | `exec_id` 指定時に冪等                                                |
| GET      | `/v1/sessions/{id}/execs/{exec_id}` | 結果取得。`404 exec_not_found` は「実行されなかった」ことを意味しない |
| POST     | `/v1/sessions/{id}/checkpoints`     | 変更なしなら `unchanged`                                              |
| GET      | `/v1/sessions/{id}/generations`     | 世代一覧（新しい順、上限50）                                          |
| POST     | `/v1/sessions/{id}/restore`         | 進行中の同一世代指定には合流                                          |

世代の個別削除、セッションの部分更新、手動 suspend は入れない。

### 4.3 ensure — `PUT /v1/sessions/{id}`

```json
{
  "template": "default",
  "env": { "LANG": "C.UTF-8" },
  "labels": { "team": "x" },
  "idle_timeout_seconds": 1800,
  "on_destroyed": "reject",
  "wait_seconds": 60
}
```

- 応答には `outcome`（`created`／`resumed`／`unchanged`／`reattached`）と `incarnation` を含める。呼び出し側は `incarnation` の変化で「作り直された」ことを検知できる。
- `template` と `env` は incarnation の間は不変。既存セッションと異なる `template`／`env` が来たら `409 spec_conflict`（サイレントな相乗りを禁止する）。ターンごとに変わる値は exec の `env` で渡す。`env` は状態レコードに平文で残るため**秘密は禁止**。
- `labels` と `idle_timeout_seconds` は後勝ちで更新する（省略時は変更しない）。
- 新規作成の意図を厳密にしたい呼び出し側は `If-None-Match: *` を付けられる（既存なら `412 session_exists`）。
- **ID の衝突検出の限界**：呼び出し側が別々の論理セッションに同じ ID と同じ spec を付けた場合、Hakoniwa は区別できない（同じ Pod とファイルを共有する。被害は同一 namespace 内に閉じる）。「異なる論理実行に衝突しない ID を振る責任は呼び出し側にある」ことを契約に明記する。

### 4.4 exec — `POST /v1/sessions/{id}/exec`

引数：`exec_id`（任意。指定すれば冪等で、再送は再実行せず既存の状態・結果を返す）、`command`（argv）、`cwd`（既定 `/workspace`）、`env`、`stdin`（上限 1 MiB）、`timeout_seconds`（既定 300、上限 1800）。

- 終了コードが非0でも `completed`（失敗は `exit_code` で判断）。タイムアウトは `timed_out`、結果を回収できなかった場合は `lost`。
- stdout/stderr は末尾 1 MiB ずつ保持（hk-execd 側、直近32件）。
- **exec の完了と checkpoint は分離**する。exec は checkpoint を行わない。

### 4.5 checkpoint — `POST /v1/sessions/{id}/checkpoints`

引数：`label`（任意、最大64文字。付けると `kind=manual`）。
対象領域に変更がなければ世代を作らず `unchanged` を返す。exec 実行中は `409`。応答には確定した世代番号と、その操作で削除された世代（`evicted`）を含める。手順は §5.4。

### 4.6 restore — `POST /v1/sessions/{id}/restore`

引数：`gen`（数値、`"head"`、または `0`＝空の状態）、`keep_current`（既定 true：現状を checkpoint してから差し替える。失敗したら restore を中止する）。
常に新しい Pod に展開して差し替える（§6）。成功後は head が `gen` になる。新しい世代は消さずに残るので、やり直しの取り消しができる。

### 4.7 destroy — `DELETE /v1/sessions/{id}?retain_seconds=<0〜604800>`

Pod を解放し、実行中の exec を強制停止する。未保存の変更は checkpoint しない。保持期間の既定と上限は7日。完全削除の順序は、`PURGING` を記録 → アーカイブとマニフェストを削除 → 状態レコードを最後に削除。冪等。

### 4.8 セッションの表現（ensure と GET で共通）

```json
{
  "id": "thread-42",
  "incarnation": "b7c1…",
  "state": "READY",
  "reason": null,
  "clean": null,
  "head_gen": 8,
  "current_op": null,
  "last_op": {
    "op_id": "…",
    "type": "checkpoint",
    "status": "succeeded",
    "gen": 8
  },
  "last_checkpoint_error": null,
  "idle_deadline": "…",
  "pod_deadline": "…",
  "abandon_at": null,
  "retain_until": null,
  "labels": {},
  "idle_timeout_seconds": 1800
}
```

`epoch`、Pod 名、IP は返さない（内部実装）。

### 4.9 内部 API（Pod 内、NetworkPolicy で coordinator からのみ）

全リクエストに Pod トークン（§7）と `X-Hakoniwa-Session-Key`、`X-Hakoniwa-Epoch` を付け、Pod 側で一致を検証する。

- hk-execd `:7071`：`POST /exec`（`exec_id` で冪等）、`GET /exec/{id}`、`GET /status`（実行中 exec 数、残プロセス数）、`POST /kill`（残存プロセスの強制停止）、`GET /healthz`
- hk-ckpt `:7070`：`POST /backup`、`POST /restore`、`GET /healthz`。presigned URL はリクエストボディで毎回受け取り、ディスクにも env にも保存しない

### 4.10 アイドル回収（Hakoniwa 都合の停止）

- 起点は「最後の ensure、または最後の操作の終了」の遅い方。GET では延長しない。exec 中は回収しない。
- 手順：checkpoint（`kind=auto`）→ `SUSPENDED(idle, clean=true)` を記録 → Pod 削除。この checkpoint は「明示 API のみ」に対する唯一の例外で、Hakoniwa 側の都合で Pod を止めるときに限る。
- checkpoint に失敗したら **Pod を残して** 5分間隔で再試行し、`last_checkpoint_error` を GET に出す。ただし Pod の連続稼働上限（§8）に達したら `clean=false` で強制解放する（Pod を居座らせる経路は必ず閉じる）。

---

## 5. checkpoint プロトコル

### 5.1 実行モデル：stateless turn（前提契約）

- **exec をまたいでユーザープロセスを生存させない**。exec 終了時（タイムアウト時を含む）に hk-execd がプロセスツリーを全停止する。バックグラウンドプロセス（dev サーバー、ウォッチャー等）は次の exec には残らない。これを API 契約として明記する。
- この契約により、checkpoint 時点では「exec の外でファイルを書く者はいない」ことが保証され、ユーザー空間ツールでの走査でも時刻スキューなしの静止コピーが取れる。契約が守られない場合（停止から漏れたプロセス）の保証は crash-consistent まで。
- exec 実行中の checkpoint は `409` で拒否する。

### 5.2 対象領域と書き込みの構造化（乖離防止）

- checkpoint 対象は `hk-data` ボリュームにマウントしたパスだけ（`/workspace`、`/home/agent/.config`、`/home/agent/.local/share` 等）。それ以外の場所（rootfs、未マウントの home 配下）への書き込みは restore やノード喪失で消える。これは仕様として明記する。
- workload コンテナは非 root＋`readOnlyRootFilesystem: true` とし、`PIP_USER`、`NPM_CONFIG_PREFIX`、`CARGO_HOME` 等のキャッシュ・インストール先を対象ディレクトリ内に向ける。「保存されない領域には書けない（書くと即失敗する）」構造にして、暗黙の乖離を防ぐ。

### 5.3 除外ルール（アーカイブに含めない）

- 秘密の標準除外（正の一覧は IMPL-SPEC「M2 後」「M3 後の追加裁定」）：`.env`、`.env.*`（`.env.example`、`.env.sample`、`.env.template`、`.env.dist` は除外しない）、`*.key`、`*.p12`、`*.pfx`、`id_rsa*`、`id_ed25519*`、`id_ecdsa*`、`id_dsa*`、`.envrc`、`.netrc`、`.git-credentials`、`.npmrc`、`.pypirc`、`.kube/config`、`.docker/config.json`、および `.ssh/`・`.gnupg/`・`.aws/`・`.azure/` の配下すべて。マニフェストに適用した除外セットを記録する。除外したファイルは restore で戻らない。
- キャッシュの既定除外：テンプレートごとに定義する（`node_modules` の扱いは §13）。
- シンボリックリンクは辿らない（リンク自体を記録し、実体は吸い上げない）。

### 5.4 手順

1. **操作ロック取得**（coordinator 内のセッションロック）。exec 実行中なら `409`。
2. **世代番号の予約**：メモリ上の `next_gen` を採番し、未コミットの世代として記録する（`parent_gen = head`、現在の `epoch` と `op_id` を保持）。
3. **静止化の確認**：hk-execd の `GET /status` で実行中 exec 数と残プロセス数が 0 であることを確認し、sidecar に `sync` をさせる。成立しなければ失敗（`not_quiescent`）。
4. **ローカルでアーカイブ確定**：sidecar が対象領域を tar+zstd でローカルファイルに書き出し、sha256 とバイト数・ファイル数を返す（アップロードしながら作らない。内容を確定させてから URL を発行するため）。対象合計が上限（§8）を超えたら `quota_exceeded` で失敗。変更がなければ `unchanged` を返す。
5. **presigned URL の発行**：coordinator が、その世代のアーカイブキー（`gens/<gen>-<op_id>.tar.zst`）への presigned PUT URL を発行する。**署名には sha256（checksum）と Content-Length を含める**ため、ストレージ側がアップロード時にサイズと内容ハッシュを強制検証する。URL の有効期限は checkpoint タイムアウト＋5分。
6. **アップロード**：sidecar が確定済みファイルをアップロードする。不一致はストレージ側が 400 で弾く。
7. **存在と整合の確認**：coordinator が `HeadObject` でサイズと checksum を確認する（全量ダウンロードはしない）。
8. **コミット＝マニフェスト作成**：coordinator が `gens/<gen>.json` を `If-None-Match: *` で PUT する。成功した時点で世代が確定し、メモリ上の head を進める。412 なら既存マニフェストの `op_id` を照合する（一致＝自分のコミットの応答取りこぼしとして成功扱い、不一致＝別の書き手がいるので coordinator は終了して再構築に入る）。
9. **ロック解放**と、世代上限を超えた分の削除（§8。削除順は `auto` → `pre_restore` → `manual` の古い順。head は消さない）。

コミット前に coordinator が落ちたら、その世代は未コミットのまま無視される（アーカイブは sweeper が作成24h後に消す）。

### 5.5 シーケンス（ゾンビ系を含む）

```
Client        Coordinator        Pod(hk-execd/hk-ckpt)        ObjectStorage
  │  checkpoint   │                     │                      │
  │──────────────▶│ ロック取得・世代予約  │                      │
  │               │ status 確認（静止）   │                      │
  │               │────────────────────▶│                      │
  │               │ backup 指示          │                      │
  │               │────────────────────▶│ tar.zst をローカル確定 │
  │               │ sha256・サイズ報告   │                      │
  │               │◀────────────────────│                      │
  │               │ presigned PUT（sha256＋長さを署名）          │
  │               │ URL を渡す           │                      │
  │               │────────────────────▶│ アップロード           │
  │               │                                     │─────▶│
  │               │ HeadObject で検証 ─────────────────────────▶│
  │               │ マニフェスト PUT(If-None-Match:*) ＝コミット ▶│
  │  gen 確定     │                     │                      │
  │◀──────────────│                     │                      │

  ゾンビ系：コミットを行うのは coordinator だけなので、旧 Pod にはコミット手段がない。
  旧 Pod が期限内の URL で書けるのは op_id 付きの未参照アーカイブだけで、しかも署名された
  内容そのものしか書けない。マニフェストが作られない世代は存在しないものとして扱われる。
  split-brain 系：2台目の coordinator が同じ世代番号にコミットしようとしても、マニフェストの
  If-None-Match で片方だけが成功し、負けた側は op_id 不一致を検知して自死する（§9）。
```

---

## 6. restore プロトコル

方針：**常に新しい Pod に展開して差し替える**。in-place 復元はしない（半分壊れた Pod が生まれない、プロセス状態もきれいになる、ノード喪失復旧と SUSPENDED からの再開が同じ経路になる）。

1. 操作ロック取得（状態は READY か SUSPENDED）。
2. 対象世代のマニフェストが存在し、削除されていないことを確認（なければ 404/410）。
3. 安全弁：Pod が生きていて `keep_current=true` なら §5 の checkpoint を `kind=pre_restore` で実行する。**失敗したら restore を中止する**（未保存の状態を黙って捨てない）。
4. **W1（epoch の予約）**：`epoch_issued = epoch + 1` を状態レコードに書く。
5. 新しい Pod `hk-<session_key>-e<epoch_issued>` を作り、Ready を待つ（上限 120 秒、超えたら `503 capacity_unavailable`）。
6. 読み取り用 presigned GET URL（対象オブジェクト1つ）を発行し、sidecar が新しい Pod の対象領域が空であることを確認してから展開する。展開時は**展開先ルート外へのパス・絶対パス・ルート外を指す symlink 経由の書き込みを拒否**する（tar slip 対策）。sha256 を検証し、不一致なら世代を `corrupt` にして失敗する。
7. hk-execd の health を確認する。
8. **W2（切替のコミット）**：`phase=ACTIVE, epoch_active=<新 epoch>, head_base=<新 head>` を状態レコードに書く。ここが差し替えの確定点。
9. 旧 Pod を削除する（UID の precondition 付き。失敗分は sweeper が掃除する）。

失敗時は W2 の前後で意味が変わる。W2 前なら「元の Pod、元の head のまま」（新 Pod は削除）。W2 後なら新 Pod が正であり、旧 Pod の削除だけが残る。

---

## 7. Kubernetes 対応付け（agent-sandbox は使わない）

v1 は agent-sandbox を使わず、coordinator が素の Pod を k8s API で直接作る。agent-sandbox が提供するもの（Claim、WarmPool、Template）は、v1 の規模では coordinator の小さなコードで代替できるうえ、v1alpha の若い API への依存を避けられる。WarmPool 相当（予備 Pod の先行作成）が起動時間の実測から必要になれば、coordinator に足すか、その時点で agent-sandbox の導入を再評価する。

| Hakoniwa の概念                | k8s リソース                                                                   | 備考                                                                                                                              |
| ------------------------------ | ------------------------------------------------------------------------------ | --------------------------------------------------------------------------------------------------------------------------------- |
| テンプレート `default`         | coordinator 内の PodSpec テンプレート（コード）                                | v1 は `default` のみ                                                                                                              |
| セッションの Pod（epoch ごと） | 素の `Pod`（§3.1 の命名とラベル）                                              | 作成・削除・watch は coordinator。削除は UID precondition 付き                                                                    |
| coordinator の単一性           | `coordination.k8s.io/v1` Lease＋Deployment `replicas: 1`／`strategy: Recreate` | Lease 取得まで API も sweeper も動かさない。喪失したら即終了                                                                      |
| 隔離                           | `RuntimeClass`（Kata Containers）                                              | 本番必須。dev/CI のみ `HK_ALLOW_RUNC=true` で外し、`isolation=runc` を記録する。本番での runc フォールバックは禁止（fail closed） |
| Pod の暴走防止                 | `activeDeadlineSeconds: 90000`（25h）                                          | coordinator が止まっていても Pod は自滅する                                                                                       |
| checkpoint 実行体              | Pod 内 sidecar `hk-ckpt`                                                       | Job は使わない（別 Pod から emptyDir は読めない）                                                                                 |
| GC・保持                       | coordinator 内の sweeper                                                       | CronJob も作らない                                                                                                                |
| 独自 CRD / DB                  | **作らない・持たない**                                                         | 状態はメモリ＋マニフェスト＋状態レコード                                                                                          |

Pod の要点：

- workload コンテナ：非 root、`readOnlyRootFilesystem: true`、`automountServiceAccountToken: false`。リソースは requests=limits（Kata は limits で VM サイズが決まる）。
- `hk-data` は `emptyDir`（sizeLimit 10 GiB）。**sizeLimit はソフト上限**で、超過時は Pod が退避され、Hakoniwa からはノード喪失と同じ扱い（head 世代まで巻き戻る）になる。アーカイブの一時ファイルもこの領域に置く（2 GiB 上限＋作業領域で収まる）。
- **Pod トークン**：Pod ごとに `token = HMAC-SHA256(coordinator のクラスタシークレット, session_key + "/" + epoch)` を導出し、Pod の env に注入する。coordinator は内部 API の全リクエストにこのトークンを付け、hk-execd／hk-ckpt が一致を検証する。導出式なので coordinator が再起動しても同じトークンを再計算でき、保存が要らない。Pod IP の再利用や古い操作のリトライが別セッションの Pod に届いても、トークン不一致で拒否される。
- NetworkPolicy：sandbox ns への ingress は coordinator から :7070/:7071 のみ。sandbox 同士は拒否。egress はオブジェクトストレージのエンドポイントとテンプレートで許可した宛先のみとし、**リンクローカル（169.254.0.0/16、IMDS）・k8s API サーバー・ノード CIDR への egress は明示的に拒否**する。sandbox 専用ノードにはストレージ権限のある IAM ロールを付けない（権限は coordinator のワークロード ID だけに閉じる）。
- sandbox 専用ノードプール（Kata 用にネスト仮想化が有効なノード）に taint を付け、他のワークロードを入れない。

### DB と agent-sandbox を足す条件

以下が必要になったら、その時点で足す（先に作らない）。

- coordinator を複数 replica で HA 化したい → 状態の正本を DB（または etcd 的な外部ストア）へ移す
- セッション数が増え、WarmPool の補充や払い出しの高度化が coordinator の手作りコードを圧迫する → agent-sandbox の Claim/WarmPool を導入する

---

## 8. 制限と既定値

### セッション単位

| 項目                              | 既定値                                                               | 備考                                                                                                                                |
| --------------------------------- | -------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------- |
| CPU / メモリ                      | 2 vCPU / 4 GiB                                                       | v1 は固定                                                                                                                           |
| `hk-data`（emptyDir）             | 10 GiB                                                               | ソフト上限（退避）                                                                                                                  |
| checkpoint 対象の合計サイズ       | 2 GiB                                                                | 超えたら checkpoint が `quota_exceeded`                                                                                             |
| 世代数の上限                      | 50 / セッション                                                      | 削除順は §5.4                                                                                                                       |
| 世代の総容量                      | 20 GiB / セッション                                                  | 50世代×2 GiB の最悪値を抑える                                                                                                       |
| 同時 exec                         | 1 本 / セッション                                                    |                                                                                                                                     |
| exec タイムアウト                 | 300 秒（上限 1800 秒）                                               |                                                                                                                                     |
| exec の stdout / stderr           | 各 1 MiB（末尾）                                                     | hk-execd が直近32件を保持                                                                                                           |
| checkpoint / restore タイムアウト | 300 秒 / 600 秒                                                      |                                                                                                                                     |
| presigned URL の有効期限          | 操作タイムアウト＋5 分                                               | 操作ごとに発行。内容（sha256＋長さ）を署名に含める                                                                                  |
| Pod 連続稼働の上限                | 24h                                                                  | Hakoniwa 側の安全上限。超過で解放し `SUSPENDED(expired)`。exec 中なら終了を待つ（最大30分）。セッション自体の寿命は呼び出し側のもの |
| アイドルタイムアウト              | 1800 秒（指定範囲 300〜14,400 秒）                                   | §4.10                                                                                                                               |
| destroy 後のデータ保持            | 既定・上限とも 7 日                                                  | 呼び出し側が `retain_seconds` で 0〜7 日を指定                                                                                      |
| 放置セッションの扱い              | SUSPENDED のまま 30 日で `DESTROYED(abandoned)`、さらに 7 日後に削除 | 予定時刻は GET の `abandon_at` で返す                                                                                               |
| env の合計                        | 32 KiB                                                               | 状態レコードの肥大防止                                                                                                              |
| labels                            | 16 組、合計 4 KiB                                                    | 同上                                                                                                                                |

### namespace 単位・クラスタ全体（初期値。設定で変更できる）

| 項目                                          | namespace              | クラスタ全体 | 超過時                       |
| --------------------------------------------- | ---------------------- | ------------ | ---------------------------- |
| 稼働 Pod                                      | 20                     | 200          | 429                          |
| 保存セッション（SUSPENDED・DESTROYED を含む） | 1,000                  | —            | 新規のみ 429                 |
| 保存総容量                                    | 500 GiB                | 監視のみ     | 新規作成と checkpoint を 429 |
| 同時 Pod 起動                                 | 5                      | 20           | 順番待ち。期限超過で 503     |
| 同時 checkpoint／restore                      | 5                      | 20           | 順番待ち                     |
| 新規セッション作成                            | 30／分                 | —            | 429                          |
| API リクエスト                                | 50／秒（バースト 100） | —            | 429                          |
| 同時 long-poll                                | 100                    | 1,000        | 429                          |

- 429 は `scope`（namespace／cluster）、`limit`、`current` を返す。全体枠の順番待ちは namespace 間のラウンドロビンとし、1つの呼び出し側に占有させない。
- **上限に達しても既存セッションを勝手に消して空きは作らない**。容量超過中もアイドル回収の checkpoint は通す（拒否すると作業を失うため）。

### 認証

- namespace あたり API キー（256 bit 乱数、保存はハッシュのみ、同時2本まで＝無停止ローテーション用）。TLS 必須。namespace はキーから決まる。OIDC は後から追加できる。

---

## 9. 障害・整合性・再構築

- **アップロード途中の失敗**：マニフェストが作られないので世代は存在しないものとして扱われ、head は動かない。未参照アーカイブは sweeper が作成24h後に消す。checkpoint が失敗しても直前の exec の結果は返す（`last_checkpoint_error` を立て、次回 checkpoint で再試行）。
- **破損の検出**：マニフェストの sha256 とアーカイブの実体を restore 時に突き合わせる。不一致なら世代を `corrupt` にして `generation_corrupt` を返す。自動で別世代へは倒さない（暗黙の巻き戻しを避ける）。
- **ノード喪失・Pod 喪失（仕様として明記）**：emptyDir は Pod とともに消える。**セッションは最後にコミットされた世代（head）まで巻き戻る**。実行中だった exec は `lost` になり、その変更は失われる。検出は Pod の watch と通信失敗の両方。遷移先は `SUSPENDED(reason=pod_lost, clean=false)` で、**自動再開はしない**。呼び出し側が `restore {gen:"head"}` で承認して再開する。
- **split-brain**：Lease が第1の防壁。すり抜けた場合の被害は「コミット済み世代」と「状態レコード」には及ばない（条件付き作成で片方だけが成功し、負けた側は `op_id` 不一致を検知して終了する）。残る被害は未 checkpoint の作業（片方の停止処理と他方の exec の競合）とクォータの二重計上で、Lease＋Recreate で実用上は閉じる。待機系は置かないので HA ではない。

### 再構築手順（coordinator 再起動時）

起動を止める段階（readiness は false のまま）：

1. Lease を取得する。
2. バケットの `_hakoniwa/instance.json`（導入単位 ID）を照合する。不一致なら起動しない（別導入のバケットを誤って掴む事故の防止）。
3. `hakoniwa.io/instance` が一致する Pod を全件取得する。
4. Pod があるセッションについて、最新の状態レコードとマニフェスト一覧を読み、§3.3 の式で head と next_gen を、epoch_issued／epoch_active から epoch を確定する。
5. 状態レコードを正として Pod を整理する：

| phase            | Pod の状況                             | 処理                                                  |
| ---------------- | -------------------------------------- | ----------------------------------------------------- |
| ACTIVE           | `epoch_active` の Pod が健全           | 引き継いで READY。他の epoch の Pod は削除            |
| ACTIVE           | `epoch_active` の Pod がない・終了済み | `SUSPENDED(pod_lost, clean=false)` を書き、残りを削除 |
| ACTIVE           | 存在するが応答しない                   | 60秒再試行し、だめなら同上                            |
| SUSPENDED        | Pod あり                               | すべて削除（停止直後か、切替前に落ちた残骸）          |
| DESTROYED        | Pod あり                               | すべて削除                                            |
| PURGING          | 問わない                               | Pod を削除し、データ削除を再開                        |
| 状態レコードなし | Pod あり                               | 孤立として10分保留し、再確認後に削除                  |

6. 引き継いだ Pod については hk-execd の `GET /status` を確認する。実行中 exec があれば**そのまま継続**させ、セッションを busy に戻す（結果は同じ `exec_id` で取得できる）。判断できない残存プロセスがあれば `POST /kill` で停止してから READY にする。
7. readiness を true にする。

公開後の段階：

8. Pod のないセッションは、アクセス時にプレフィックスから個別に読み込む（状態レコード＋必要ならマニフェスト一覧）。
9. 裏で全件走査し、セッション数・容量・期限切れ・未参照アーカイブを集計する。終わるまで**新規 ID の ensure だけ** `503 rebuilding`（`Retry-After` 付き）とする。

安全弁：孤立 Pod が5個以上かつ全体の半数を超えたら、自動削除を止めて警報を出す（バケットの設定ミスで全 Pod を消さないため）。

### 実行中だった操作の扱い

| 操作            | 落ちた時点         | 再起動後                               |
| --------------- | ------------------ | -------------------------------------- |
| exec            | 実行中             | 継続。結果は同じ `exec_id` で取得可    |
| checkpoint      | マニフェスト作成前 | 未コミット。head 不変。再実行する      |
| checkpoint      | 作成後・応答前     | コミット済み。再実行は `unchanged`     |
| restore／起動   | W2 前              | 旧 Pod と旧 head のまま。新 Pod を削除 |
| restore／起動   | W2 後              | 新 Pod が正。旧 Pod を削除             |
| 停止（idle 等） | SUSPENDED 記録前   | READY のまま。次の sweep でやり直す    |
| purge           | 途中               | 再開する                               |

---

## 10. セキュリティの最低限

- 世代データには秘密が混ざりうる前提で扱う。§5.3 の標準除外を必ず適用する。それでも混入した秘密は過去世代に保持期限まで残ることを仕様に明記する。
- ストレージ：バケットは非公開、サーバーサイド暗号化（プロバイダ管理キー）。セッション間の分離はプレフィックス・presigned URL・NetworkPolicy のすべてをセッション単位に閉じることで担保する。漏れても影響は自セッションの範囲。
- 認可：全 API で namespace の所有チェック（他の呼び出し側の `session_id` への操作は「存在しない」と同じ 404 にする）。
- presigned URL と資格情報はログに出さない。Pod の ServiceAccount にはクラウドの ID を紐付けない。
- **ID の露出面**：生 ID が出るのは、ストレージのプレフィックスとアクセスログ、手前のプロキシのアクセスログ（URL パス）、マニフェストと状態レコード（非公開バケット内）だけに抑える。Pod のラベル・coordinator のログ・メトリクスのラベルには生 ID を入れない（ログは `session_key` が主キー、メトリクスは namespace まで）。プロキシのアクセスログのマスクは運用要件とする。
- セッション単位の即時抹消（鍵破棄による crypto-shredding）は v1 では持たない。必要になったらセッションごとの暗号化鍵を足す。

---

## 11. 設計確定前の検証項目（PoC・一次情報確認）

実装に入る前に潰すブロッカー。

1. **対象ストレージの前提条件（最重要）**：`If-None-Match: *` の条件付き作成が同時作成時に片方だけ成功すること、および作成直後の一覧・読み取りの強い整合性。この2つが崩れると設計の前提自体が崩れるため、対象プロバイダ（S3／GCS の XML API／MinIO 等）ごとに実装前に試験し、外れたプロバイダは非対応とする。
2. **presigned PUT での sha256・Content-Length の署名**への対象プロバイダの対応。未対応の場合は、サイズと改ざんの防止が restore 時検証による「検出」に格下げになる（その旨を明記して採否を決める）。
3. **Kata on Kubernetes の実測**：Kata 用ノードプールで、1万ファイル／200 MB のディレクトリに対する tar 作成・展開時間（virtio-fs のメタデータ性能が律速になる懸念）、Pod のコールドスタート時間、ノードあたりの Pod 密度、アーカイブ一時領域を含む emptyDir の sizeLimit の効き方。
4. **ワークスペース前提の確定**：想定サイズと中身（特に `node_modules` 等の依存キャッシュを含めるか）。これが tar フル方式の成否を決める。
5. **stateless turn の受容**：利用側（エージェントハーネス）が「exec 間でプロセスが残らない」契約を受け入れられるか。
6. **Kata Containers の前提**：RuntimeClass 名、ノード要件（ネスト仮想化）、未サポート機能、`activeDeadlineSeconds` が Kata でも期待どおり Pod を止めるか、guest 内 cgroup の扱い。
7. **ネットワーク**：CNI のドメイン名指定 egress 対応（標準の NetworkPolicy は宛先をドメイン名で指定できない）。非対応なら IP 範囲指定か egress プロキシで代替する。
8. **再構築時間**：1,000セッション規模での起動時処理と全件走査の所要時間（列挙の並列度を調整する）。

---

## 12. MVP の段階分け

### Phase 1（最小で動く形）

- coordinator は単一 Go バイナリ。DB なし、agent-sandbox なし、独自 CRD なし。Lease と Recreate 戦略は最初から入れる。
- テンプレートは `default` のみ、ベースイメージ固定（hk-execd 同梱）。セッションは素の Pod を直接作成（コールドスタートのみ）。
- API：ensure（起こす意味論つき）、GET セッション／一覧、exec（`exec_id` 冪等、結果は hk-execd 保持）、checkpoint（明示のみ＋idle 回収時）、restore（新 Pod 差し替え）、destroy（`retain_seconds`）、世代一覧。
- tar+zstd フルアーカイブ、コミット＝マニフェスト作成、状態レコード、epoch の先行記録、Pod トークン、sweeper（孤立 Pod・idle 回収・pod_lost・期限切れ・未参照アーカイブ掃除）。
- 操作ごとの presigned URL（内容を署名）。保持ポリシーとクォータ（§8）。
- Kata 必須（dev のみ runc）。NetworkPolicy（IMDS 拒否を含む）。最低限のメトリクス（checkpoint 時間・サイズ・失敗数、restore 時間、namespace 単位の使用量）。

### Phase 2（必要になったら）

- exec 出力のストリーミング、exec キャンセル、出力全量のオブジェクトストレージ保存。
- in-place restore（高速化）。世代の物理間引きの最適化。
- 資格情報の egress 注入。セッションごとの暗号化鍵（crypto-shredding）。
- 複数テンプレート、カスタムイメージ。WarmPool 相当の予備 Pod。
- 差分 checkpoint（数 GB 級が必要になった場合に kopia を再評価）。

### やらないこと（v1）

fork、メモリスナップショット/CRIU、rootfs 全体の checkpoint、インバウンド公開、exec による暗黙の再開、GPU、1セッション複数エージェント・同時複数 exec、セッションをまたぐ dedup、ストレージの階層移動、独自 CRD、汎用エンジン抽象、本番での runc/gVisor フォールバック、coordinator の HA（待機系）。

---

## 13. 契約の安定性と未決事項

### v1 で固定する契約（外部システムが依存する面）

| 面               | 内容                                                                                                                                                          |
| ---------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| API              | パス、メソッド、既存フィールドの意味、エラーコード、`state` の値                                                                                              |
| 意味論           | ensure は起こす（clean な場合のみ）／exec は起こさない／損失を伴う復帰は明示 restore／exec をまたいでプロセスは残らない／destroy 済み ID は既定で再接続しない |
| ID               | namespace と session_id の文字種・長さ、大小文字の区別、「ID に個人情報・秘密を入れない」                                                                     |
| プレフィックス   | `<namespace>/s-<id>/` と `gens/<gen 10桁>.json`                                                                                                               |
| 世代マニフェスト | `hakoniwa.manifest/v1` の既存フィールド。アーカイブは必ず `archive.path` から引く                                                                             |
| アーカイブ       | tar+zstd、`content.roots` からの相対パス                                                                                                                      |
| 上限             | 「上限があり、超過は 429」という形式（数値自体は変えてよい）                                                                                                  |

- フィールドの追加は互換とみなし、読み手は未知のフィールドと `reason` を無視する。削除や意味の変更は `/v2` とする。
- ストレージは呼び出し側から**読み取り専用**とし、直接の書き込みと削除は契約外とする。
- 変えてよい内部実装：Pod 名、ハッシュの長さ、ラベル、epoch の扱い、アーカイブのファイル名、`state/` 配下の配置と形式（ただし coordinator 自身は旧形式を読めること）、内部 API、sidecar 構成、Lease、sweeper の周期、変更検出の方式、圧縮レベル、上限の数値。

### 未決事項（ユーザーの判断が要るもの）

| # | 論点                                                          | 推奨                                                                                                    |
| - | ------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| 1 | プレフィックスに生の session_id が出る点を受け入れるか        | 受け入れる（露出面は §10 の範囲に抑えた）。ただし公開後は変えられないため、ここだけは着手前に確定したい |
| 2 | `node_modules` 等の依存キャッシュを checkpoint 対象に含めるか | 含める（復元の自己完結性優先）。サイズ上限 2 GiB で抑え、実測で調整                                     |
| 3 | 認証は API キーで確定してよいか                               | API キーで確定（呼び出し側は少数の信頼済みシステム）。OIDC は後付け可能                                 |
