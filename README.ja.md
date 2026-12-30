# StateRipple v0.1.2

[English](README.md)

*任意のグラフ上で、状態の波及を決定論的に計算する。*

StateRippleは、オフラインで動作するライフゲーム型の汎用ハーネスです。有向グラフとSeedを読み込み、すべてのNode（セル）を世代ごとに同期更新して、最終的なRisk、伝播のTrace、入力のCanonical SHA-256を出力します。NodeとEdgeは、サービス、データベース、ジョブ、サプライヤー、パッケージなど何を表してもかまいません。kindは自由なラベルで、語彙の制限はなく、伝播はkindに依存しません。v0.1.0で唯一の例外は、ラベル`test`に対するReport上の規約です（伝播ルールの節で説明します）。LLM、ネットワークサービス、DB、Git、Go toolchain、外部Goライブラリのいずれも必要としません。

GitとGoによる解析は、GoリポジトリからSnapshotを作る任意のAdapter（`analyze`）です。Coreの必須要件ではありません。

StateRippleは、以前は作業名RiskLife（`github.com/cottondesu/risklife`）として開発していました。旧リポジトリは削除済みで、現在のModuleは`github.com/cottondesu/stateripple`です。

Riskは伝播した優先度であり、確率ではありません。Risk=0は安全性の証明ではありません。`complete`は、与えられた入力に対する計算が完了したことを意味します。入力が現実を完全に表していることや、システムが正しいことは意味しません。

## ビルドと実行

Go 1.26以降を使い、ローカルのチェックアウトでビルドします（対象系列は1.26と1.27。Go 1.23〜1.25ではStateRipple v0.1.1以降をビルドできません）。

```sh
go build -o stateripple ./cmd/stateripple
./stateripple version
./stateripple simulate --input testdata/generic-supply-chain.json --format text
./stateripple simulate --input testdata/generic-supply-chain.json --format json
./stateripple simulate --input testdata/example.json --format json --out /tmp/stateripple-report.json
```

`simulate`はSnapshotファイルと実行ファイルだけで動作します。リポジトリ外、`.git`のないdirectory、`git init`直後でHEADのないリポジトリ、`PATH`に`git`も`go`もない環境のいずれでも動作します。`help`と`version`も同様です。SnapshotとReportの形式は[スキーマ文書](docs/SCHEMA.md)を参照してください。

Snapshotは1つのJSONファイルです。

```json
{
  "schema_version": 1,
  "ruleset": "risk-propagation-v1",
  "max_generations": 16,
  "nodes": [{"id": "mine", "kind": "supplier"}, {"id": "smelter", "kind": "facility"}],
  "edges": [{"from": "mine", "to": "smelter", "kind": "ships_to", "attenuation": 0}],
  "seeds": [{"id": "mine", "risk": 3, "reason": "flood"}]
}
```

| 終了コード | 意味 |
|---|---|
| 0 | 完了した結果（`status: complete`） |
| 1 | 入力・使用法・設定・実行・出力のエラー。終了コード1は出力の不存在を保証しません。stdoutに部分出力が残る場合や、公開後のcleanup失敗で完成済みの`--out`ファイルが残る場合があります |
| 2 | 不完全な結果（`status: incomplete`）。固定点を確認せずに世代上限へ達した場合、またはAdapterの証拠が不完全な場合 |

## 伝播ルール：RiskPropagationV1

各NodeのRisk `R(v)`は`{0,1,2,3}`です。Edge `u → v`は「uの状態がvに影響する」ことを表し、明示的なattenuation `a ∈ {0,1,2,3}`を持ちます。各更新は前世代だけを読みます。

```text
R_next(v) = max(R(v), Seed(v), max over u→v of max(0, R(u) − a(u,v)))
```

| Attenuation | Risk 3の伝播元からの寄与 |
|---|---|
| 0 | 3 |
| 1 | 2 |
| 2 | 1 |
| 3 | 0 |

attenuation 4以上、負値、非整数、範囲外の数値は拒否します（exit 1）。Riskが3を超えないため、より大きなattenuationには追加の意味がありません。Riskの範囲を変える場合は、このRuleの変更ではなく新しいRuleとして扱います。Edge kindはラベルにすぎず、kind名からattenuationを推測しません。

| Risk | 名前 | 意味 |
|---|---|---|
| 0 | Dormant | 今回の伝播では非活性 |
| 1 | Watch | 間接的な影響候補 |
| 2 | Active | 優先度の高い候補 |
| 3 | Critical | 直接のSeedまたは強い伝播根拠 |

Generation 0でSeedを適用します。既定の上限は16更新です（`max_generations`で1..1024を指定可能）。上限には、固定点を確認する最後の無変化更新を含みます。Riskは増加しかしないため、有限のGraphは`max(1, |V|)`回以内の更新で固定点に達します。cycleやself-loopがあっても停止します。attenuation 0はRiskを減衰させずに伝えるため、n Nodeのattenuation 0の鎖はn回の更新を必要とします。上限1024では、1024 Nodeの鎖はcomplete、1025 Nodeの鎖は`incomplete`（exit 2）となり、`complete`にはなりません。

上限で停止した結果は、固定点の下限です。出力されたRiskが収束値を上回ることはありませんが、セルのRiskが収束値より低い（0を含む）、`test_targets`に対象が欠ける、または低いRiskで載る、最終causesが空または一部だけになる、ということがありえます。確定した結果が必要な場合は、`max_generations`を大きくして再実行してください。詳細は[Trace semantics](docs/SCHEMA.md#trace-semantics)を参照してください。

ConwayのGame of Life（B3/S23）とは異なり、近傍数による誕生・死滅はなく、状態は減少しません。単調な最大値伝播です。「ライフゲーム型」は、セルを世代ごとに同期更新する構造だけを指します。

Reportには、全セル、Seed理由、最大Riskを支える同点原因、初回活性化世代、変化した世代履歴、警告、停止理由、入力SHA-256が含まれます。`test_targets`は、kindが`test`に完全一致し、Riskが正のNodeを投影したフィールドで、汎用Graphでは通常空です。Coreが解釈するkindはこれだけで、v0.1.0では以前のReportとのバイト互換を保つために残しています。この規約は`simulate`にも適用されます。ソフトウェア以外のGraphでもラベル`test`を使うと、そのNodeが`test_targets`に入り、Text出力がテスト向けの文言になります。意図しない場合は別のラベルを使ってください。Text出力のGit節とテスト節は、`analyze`のReportか、テスト対象がある場合にだけ表示します。

## 任意のGit + Go Adapter：analyze

単一Goモジュールの、コミット済みでクリーンなリポジトリのルートから解析します。

```sh
/path/to/stateripple analyze --base HEAD~1 --format json
/path/to/stateripple analyze --base HEAD~1 --format text
/path/to/stateripple analyze --base HEAD~1 --format json --out /tmp/stateripple-analysis.json
```

`analyze`には対応するGoツールチェーン（1.26または1.27。その他のGoバージョンはStateRippleの実行非対応）と、global option `--no-lazy-fetch`を備えた**Git 2.45.0以上**が必要です。`analyze`の実行時に限り、情報収集の前にオプションの実動作とversionを確認します。非対応・未インストールなら要件エラー/exit 1で停止し、安全性を下げるfallbackはありません。解析対象リポジトリ自身の`go.mod`が古いGoバージョンを宣言することは妨げません。StateRippleは解析対象モジュールのdirectiveを変更しません。Apple Gitは独自の配布versionを持ち、実測した同梱Apple Git 2.30.1は非対応です。`simulate`、`help`、`version`はGitもGoも必要としません。

baseの既定値はHEADの親です。比較先はHEADで、未コミット変更は対象外です。追跡対象の変更やignoreされていない未追跡ファイルがある場合は拒否します。ignoreされたビルド成果物は区別します。出力はstdout、診断はstderrです。`--out`を指定しなければファイルは作成しません。次回解析時の未追跡ファイルを避けるため、出力先はリポジトリ外を推奨します。

Go情報収集の前後で、追跡対象の通常ファイルの生バイトと実行属性をHEADのtreeと照合します。`assume-unchanged`や`skip-worktree`は一致の証拠として扱いません。clean/smudge filterや改行変換によって生バイトが異なる場合もエラーです。Goが実際に使用するignoredファイルは、native build入力も含めincompleteとなります。`diff.ignoreSubmodules=all`でもgitlink変更を検出し、submodule解析は未対応のためincompleteとします。

Snapshot入力は通常ファイルに限定し、FIFO、socket、device、directoryは拒否します。`--out`は新規ファイルだけを作成します。既存の通常ファイル、hardlink、symlink（danglingを含む）、directory、特殊ファイルはすべて拒否し、内容、ACL、xattr、owner/group、permission bitsを変更しません。同じdirectoryの一時ファイルへprivateな`0600`で全内容を書込・sync・closeし、排他的hardlink（`os.Link`）で公開します。競合で作成されたentryも置換しません。hardlink非対応環境ではエラーとし、renameへのfallbackは行いません。毎回新しい出力先を指定してください。使用例の出力先も未作成である必要があります。Textの制御文字escape、JSONの値とCanonical JSONの契約は維持します。stderrの診断は1件につき1行です。パス、revision、flag名、tool出力に含まれる制御文字、Unicodeの行区切り、双方向制御文字、不正なUTF-8は、`\n`、`\x1b`、`\u202e`のようなescapeで表示します。そのため、悪意のあるファイル名でログ行を偽装したり端末を操作したりすることはできません。これらの文字を含まない名前の表示は変わりません。

AdapterはGo Profileの汎用Graphを生成します。Nodeは`package`と`test`、Edgeは`prod_import`（package → package、attenuation 1）、`test_import`（package → test、attenuation 1）、`own_test`（package → test、attenuation 0）です。BがAをimportすると、EdgeはAからBに向きます。testノードから外向きのEdgeはありません。Adapterは収集したGraphごとにこのProfileを検証し、違反時はexit 1で失敗します。汎用Coreはこの制約を`simulate`に課しません。

通常のGoソース変更はpackageを3、テストのみの変更はtestを2でSeedします。テスト変更だけでproduction側へ逆伝播しません。`go.mod`または`go.sum`変更は全packageを3にします。embed対象は所有するpackageまたはtestをSeedします。明確に無関係な文書は除外した事実を記録し、不明な変更はincompleteとします。

現在の`go list`が報告するassembly、C/C++/Objective-C/Fortran、header、SWIG、system object入力は所属packageを3でSeedします。現在のビルド条件で除外された入力や所有先不明の入力はincompleteです。到達可能なversion付きremote replaceはcacheで正常解決できる場合に対応します。到達可能なdirectory replaceや未解決のlocal/remote依存はincompleteです。未使用replace（存在しないdirectoryを含む）だけではincompleteにしません。対象は現在の`./...`から到達するdependency/test packageで、全directiveではありません。workspace/nested moduleの制約は別途適用します。`go.mod`変更時は未使用directiveでも全packageをSeedします。

A → B → C → DでAを3にすると、最終Riskは3、2、1、0です。自身のテストも同じ値になります（[例](testdata/example.json)）。テスト対象はRisk降順、同点ではID昇順です。テストは自動実行しません。

## 決定論と制約

すべてのGit子プロセスへ`GIT_NO_LAZY_FETCH=1`、`GIT_TERMINAL_PROMPT=0`、`GIT_OPTIONAL_LOCKS=0`を指定し、親の値を上書きします。親環境は変更しません。直接のGit呼び出しには`--no-lazy-fetch`も付けます。Trace2を含む`GIT_TRACE*`を子環境から除外し、診断traceによる誤incompleteやtraceファイルへの書き込みを防ぎます。実際の読み取りエラーはwarningへ残します。Goのbuildvcsが起動するGitにも同じ環境を継承します。これはGit/Go取得制御でありOS通信隔離ではありません。インストール済みtool、repository設定のhelper、credential helper、wrapperは信頼対象です。

base embed解析はNUL区切りの`ls-tree`でbaseツリーを列挙し、通常の全`.go` blobをOID指定の`cat-file blob`で1つずつ読み取ります。欠落blobがあっても別ソースが一致するとexit 0になる`git grep`への依存を解消しました。存在確認だけでは内容の読み取り成功を証明できません。全必要ソースの読み取り・対象コメント解析が成功するまでbase分類を採用せず、各失敗を診断します。有効な現在グラフがある場合はincomplete/exit 2、継続不能ならerror/exit 1です。base完全性が未確認の未所有文書は`excluded_document`でなく`unknown`とします。baseツリー上の`.go`で終わるsymlinkも未対応のbaseソースとしてbase embed解析をincompleteにします。完全なbaseでは従来の`former_embed`分類を維持します。partial cloneは解析に必要なcommit/treeと全base Go blobをローカルに保持する必要があります。欠落を補完せず、暗黙fetchしません。混在欠落fixtureでobject store不変とfetch試行0を検証しています。

base embed照合はbaseのembedソースを決定的なソート済みパス順で走査し、ディレクトリ・キー準備ループと整列前後および照合中`2^20`作業単位ごとにcontext取消を確認したうえで、累積作業量を`2^33`単位（`8,589,934,592`）、単一の`filepath.Rel`／`path.Match`呼び出し上限を`2^25`単位（保持owner 1件あたり`8,192`単位）に制限します。作業量上限（または単一呼び出し上限）超過時は部分一致結果を破棄してwarningを記録し、未確認の文書を`unknown`に保ったままincomplete（exit 2）とします（非Seed ownerに対する新規拒否は導入せず、context取消は従来どおり致命的exit 1です）。また、Report構築時にはwave 0・伝播wave・最終cellの全経路共通で割当前に累積予算（`Cause`上限`250,000`件、およびJSON/Textのエスケープ増幅を考慮したSnapshot由来出力文字列予算`16 MiB`＝`16,777,216`バイト）を適用し、超過時はReportや新しい`--out`ファイルを一切生成せずexit 1で失敗します（上限内の出力バイト列・hashは不変であり、厳密なプロセスRSS上限は保証しません）。

JSONとTextは同じ出力パス検査を使用します。既存directoryは末尾セパレーターの有無にかかわらず拒否し、directory/dangling symlinkと`.`・`..`も拒否します。OSのパス区切り文字で終わる引数は、存在しないパスも含め正規化前に拒否します。末尾区切りを削除して別の出力先へ読み替えません。新規ファイル限定のatomic No-Clobber公開は維持します。

親パスは元の表記のまま解決します。`nx`が存在しない`nx/../report.json`はエラーとなり、directory symlinkに続く`..`はsymlink先を基準に解決します。実際の出力先にある既存entryも保護します。安定した信頼できるdirectoryが必要という制約は残ります。

既知のP3制約とv0.1.2時点の状態は次のとおりです（NF-04はv0.1.1で対応済み、残りは未修正）。

| Finding | 現在の動作と回避策 |
|---|---|
| NF-03 | 無関係な文書を含む全tracked symlinkを検査します。directory/dangling targetはerror、通常targetはincompleteです。通常ファイルのcheckoutを使用してください。 |
| NF-04 | v0.1.1以降、Goコマンドの前にメタデータのみの候補preflightを実行します。下記のGoおよびnative sourceの通常名候補（先頭が`.`/`_`でない）はstatで検査し、内容は開きません。非ルートの`.`/`_`開始directory、`testdata`、`vendor`、`.git`、nested module配下は除外し、ルートmoduleは必ず検査します。特殊・dangling・不明な入力はexit 1でfail closedし、Reportは出力しません。走査は遭遇250,000 entryを上限とします。各`go`コマンドは300秒の期限と2秒のpipe WaitDelayを持ち、公開flagや環境変数の設定はありません。macOS/Linuxでは各`go`コマンドを専用のprivate supervisor配下で実行します。supervisorはStateRippleバイナリ自身をsupervisor roleとして再実行した子process（予約済み環境変数`SR_F03_ROLE`/`SR_F03_NONCE`でのみ起動し、protocol descriptorがpipeでなければstderr 1行の理由付きexit 125で拒否）であり、自身のprocess group内で実際の`go`コマンドを第二の専用process groupの直接子として起動します。workerのwaitもsignalもsupervisorだけが行います。exitをreapなしで観測し（`waitid` `WNOWAIT`）、signal権限が有効な間のみ所有groupへSIGKILLし、単一のwait完了後は二度とsignalせず、外部回収を検出した時点（観測点での`ECHILD`。検出は観測点の配置に依存し、全知ではありません）以降も恒久的にsignalを停止します（当該経路は致命的exit 125として報告）。supervisorは回収したworker終了状態を自身のexitにmirrorし（同一exit code、またはsignal dispositionを既定に戻してから同一signal）、CLIは報告された完了状態をframe順序と無関係に検証し（cause/`ECHILD`/未回収/重複は致命的）、supervisor自身の終了状態との一致を要求します。CLI自身は`go`processへsignalせず、supervisor teardownは単一goroutineで順次実行します（10秒のguard内でreapなし観測し、未終端の場合のみkill、その後に単一の`Wait`）。これにより親側のkill/wait競合を排除します。他OSはstub supervisor role付きの直接子cancelを維持します。取消時はフェーズごとにsupervisor進行の待機を制限します。取消後にsupervisorがそれ以上進行しない実行ループ中の取消は、30秒の進行期限と2秒のpipe deadline、10秒のteardown guardで抑えられます（SIGSTOP中のsupervisorで実測約42秒）。一方、取消後にsupervisorがfinalizationへ進行した場合や、finalization/drain中に初めて観測された取消は、それらの待機では抑えられず、実測66〜68秒、合成上限は約70秒です。無取消の本番経路は各コマンド300秒の期限にこれらのフェーズが加算され、SIGSTOP中のsupervisorで実測約342秒、合成上限は約370秒です（約372秒という従来の表記は本番の300秒期限を持たないテスト専用構成の値でした）。これらはカーネル進行を前提としたフェーズ依存の実測値であり保証上限ではありません。一律の取消時間契約はmaintainerの決定待ちです（G4）。CLIがSIGKILLされるとsupervisorが制御pipeのEOFを検出してworker groupを停止・回収し終了します。supervisor自身がkillされた場合、workerはCLIからsignalされず（CLIはworker PIDを所有しない）自力で終了し、StateRippleは回収しません（Decision 3残留）。旧来の観測エラー時PID安全性欠陥（F-03）は本設計で対処済みであり、残留リスクは利用条件の下でD3-B（2026-11-09）として条件付き受容済みです。timeout/取消は致命的なexit 1で、部分Go JSONは破棄され、Reportも新しい`--out`も作成しません。有用なデータが残る通常の依存失敗はincomplete/exit 2を維持します。preflightはGoの全発見処理を再現せず、Go 1.25以降の`go.mod` `ignore`対象directoryも保守的に走査し（250,000上限に算入）、リポジトリ外のlocal `replace`先は走査しません。preflight後の差し替えは競合のままです。親SIGKILL後、group脱出後、kernel上停止不能な状態でのcleanupは保証しません。親自身のprocess groupだけをSIGKILLしても分離されたGo子groupは残り得ます（F-01B残留リスク。外部隔離前提の条件付き受容: D3-B 2026-11-09）。wrapper/helper隔離とOS通信隔離も提供しません。無人の可変・共有CIでは引き続きTERMを先行し、強制終了時はすべての子孫を包含するcontainerやcgroupなどの隔離境界全体を対象にしてください。macOSで同等の完全回収が成立するかは未検証です。プロセス管理の利用条件と非保証事項: supervisor設計の安全性は、順序と所有権、および未回収の子のIDが予約され続けるというOSの規則の上に成り立っており、すべてのsignalの前にOSへ再問合せは行いません。StateRippleのプロセスにdebuggerや外部reaperをattachせず、child終了（SIGCHLD）の扱いを変えるコードを読み込まないでください。Linuxでは、最も強い同一性確認（pidfd）がkernelとsandboxの設定で許可されることを追加の前提とします。これらの条件内でも、子の回収とStateRippleがそれを知覚する間の短い窓（現行コードは逐次実行であり、変更のたびにreviewされる性質であって無条件保証ではない）、そして完全回収後の数値PID/PGID再利用は原理的に排除できないため、任意環境への安全性は約束できません。検証済みプラットフォーム範囲はmacOS/arm64とLinux/arm64のみです。下記の「プラットフォーム対応（プロセス安全範囲）」も参照してください。下記のrunbookを参照してください。 |
| NF-05 | 公開後cleanup失敗は「公開済み」と明示してexit 1となり、一時hardlinkが残る場合があります。完全な出力を確認し、権限回復後に残留linkを除去してください。 |
| NF-06 | 長い出力basenameは一時suffix追加でNAME_MAXを超える場合があります。短い名前を使用してください。 |
| NF-07 | Goが除外する`testdata`配下でもtracked nested `go.mod`はincompleteです。制約を受け入れるか、解析用checkoutでfixture moduleファイルをrename/untrackしてください。v0.1.1のpreflightはnested module配下を走査しませんが、このincomplete分類は変わりません。 |
| NEW-01の処理時間 | base embed解析はbaseの`.go`ファイルごとに`git cat-file blob`を1回起動します。Apple M1実測で100 / 1,000 / 10,000ファイルが約2.2秒 / 20.8秒 / 182秒です。大規模repositoryではCIの時間枠に考慮してください。stream型`cat-file --batch`読み取りはv0.1.2より後へ延期しており、未実装です。 |

CLIの`help`と`version`はv0.1.2を表示し、通常のText Reportはbyte互換のため旧来の`StateRipple v0.1.0`見出しを維持します。別repositoryの`stateripple-skill` package 0.1.1はCLI v0.1.0を厳密に要求し、CLI v0.1.1およびv0.1.2を自動には受け入れません。

preflightの対象拡張子は大文字小文字を区別する`.go`、`.c`、`.h`、`.cc`、`.cpp`、`.cxx`、`.hh`、`.hpp`、`.hxx`、`.m`、`.s`、`.S`、`.sx`、`.f`、`.F`、`.for`、`.f90`、`.swig`、`.swigcxx`です。インストール済みGo 1.26.1と1.27.1の`go/build`で認識される集合を確認しました。通常のnativeファイルは通過します。`.syso`は今回のbuild constraint対策から除外しますが、`.syso`に関する特殊ファイル問題がすべて不存在であるとは主張しません。

### Go子プロセスへの対処（runbook）

macOSとLinuxでは、各`go`コマンドはStateRipple親とは別の専用process groupで実行されます。SIGINT/SIGTERMはcontext cancellationとして処理され、それ以外のsignal固有cleanup経路はありません。SIGHUPは対応する取消signalではなく、cleanupを保証しません。StateRipple自身のプロセス制御は所有するgroupまでです。job全体を包む隔離境界の管理は外部supervisorの責任です。

**通常の取消（推奨）:**

1. StateRipple親へSIGTERMまたはSIGINTを送信します。
2. 終了を待ちます。所有するGo process groupは停止され、直接の子は回収されます。
3. container/cgroupまたはsupervisorが管理する子孫プロセス一覧全体を確認します。親のPGIDだけを調べても、分離されたGo groupは列挙できません。
4. exit codeと診断を保存します。

**強制終了（通常の取消が完了しない場合のみ）:**

1. containerやcgroupなど、jobの隔離境界を特定します。
2. その境界がjobの子孫プロセスをすべて包含していることを確認します。
3. 他のjobや他ユーザーのプロセスを含まないことを確認します。
4. container runtimeまたはcgroup managerを使い、隔離されたjob全体を停止します。
5. 残留プロセスがないことを確認します。

親だけ、または親のprocess groupだけをkillする操作は完全回収手段ではありません。親SIGKILL時に親側でcleanupは実行されず、private supervisorのEOF検出による停止・回収はsupervisorが生存している間の所有worker groupのみを対象とします（supervisor自身がkill・停止された場合はworkerが自力で終了するだけでStateRippleによる回収はなく、Decision 3残留です。worker groupから離脱した子孫は一切の保証対象外）。この残留はF-01Bとして、外部実行環境が隔離境界を提供することを前提に条件付き受容済みです（D3-B、2026-11-09）。Linuxではcontainer/cgroup管理を優先してください。macOSで同等の完全強制回収が成立するかは未検証であり、保証しません。今後のリリースに向けた設計候補: Linux `Pdeathsig`、cgroup制御、process group構造の全面変更、検証済みSIGHUP対応。F-03（子観測エラー後のsignal安全性）はv0.1.1以降のprivate supervisor設計で対処済みです。workerのwaitを唯一所有するsupervisorだけがworkerへsignalします。signal権限は順序と所有権、および未回収の子のIDが予約され続けるというOSの規則の上で決まります（すべてのsignalの前にOSへ再問合せは行いません。reapなし観測は定義済みの観測点を対象とし、外部回収の検出は観測点の配置に依存し全知ではありません）。所有権喪失は回復ではなく致命的として扱います。残留リスクはD3-B（2026-11-09）として条件付き受容済みです。

実測結果、互換性の範囲、対応候補は[VALIDATION.md](docs/VALIDATION.md)に記載します。

同じ正規化Snapshotから、同じ状態、Trace、世代数、SHA-256、JSONバイト列を生成します。入力収集はHEAD、ツールチェーン、ローカル依存関係、ビルド条件に依存します。エンジンは時刻、乱数、ネットワーク、浮動小数点Risk、並列更新を使用しません。

全Go解析子プロセスの環境を共通builderで固定します。`GOPROXY=off`、`GONOPROXY=none`、`GOVCS=*:off`、`GOSUMDB=off`、`GOTOOLCHAIN=local`、`GOWORK=off`、`GO111MODULE=on`、`GOENV=off`、`GONOSUMDB=none`と空の`GOFLAGS`/`GOEXPERIMENT`/`GOPRIVATE`/`GOINSECURE`を適用し、listに`-mod=readonly`を指定します。private設定によるproxy迂回、直接VCS取得、toolchain自動取得を防ぎ、保存済みGo設定やflags注入を無効にします。親GOFLAGS/GOEXPERIMENTが空でなければincompleteのwarningを残します。明示的なGOOS、GOARCH、CGO_ENABLED、cacheパスを保持し、親環境や永続設定は変更しません。cache済み依存は利用でき、欠落はエラーまたはincompleteです。これはGo取得ポリシーでありOSの通信隔離ではありません。インストール済みtool、wrapper、外部cache helperは信頼対象です。Snapshot上限とHashは[SCHEMA.md](docs/SCHEMA.md)に記載します。

静的importだけでは全実行時依存を捕捉できません。動的ロード、生成コード、異なるbuild tags、workspace、ネストしたモジュール、ローカルreplaceには保守的な制約があります。全プラットフォームではなく現在のターゲット環境と標準ビルド条件を解析します。削除ファイルや消えたテストの所有先を特定できない場合はincompleteです。テスト対象0件は検証不要の証明ではありません。他のソフトウェアより品質が高いという主張は行いません。

解析中のcheckoutと出力directoryは安定した信頼できる状態を保ってください。解析検査はfilesystem transactionではありません。Unix入力はnonblockingでidentityを再確認し、他環境には事前検査/openの競合が残ります。出力の親directoryを解決し公開前にidentityを再検査しますが、悪意ある親directoryや一時名の差し替えをportable path APIだけでは完全に排除しません。directoryと公開entryが維持される条件では同時writerの成功は高々1件です。公開後のcleanup失敗は「公開済み」と明示してexit 1になります。exit 1でも出力が存在する場合があります。cleanup失敗やcrashで一時hardlinkが残る可能性があり、directory fsync/crash durabilityは保証しません。macOS出力とLinuxコンテナのtmpfs/overlay出力について、競合とmetadata保持を含め実測しました。Windows実行時は未検証です。「Go 1.23.12がmacOS arm64ローカル、Linux arm64コンテナ、GitHub ActionsのLinux amd64でビルドと全テストに成功した」のはv0.1.0の記録であり、v0.1.1はGo 1.23〜1.25でビルドできません。現行のv0.1.1ツールチェーン実績は[VALIDATION.md](docs/VALIDATION.md)に記載します。

### プラットフォーム対応（プロセス安全範囲）

StateRippleは複数OS向けにbuildできますが、プロセス安全性の検証（上記private supervisor設計）は**macOS/arm64とLinux/arm64のみ**で、各々native検証済みです（判断D4と承認済みプラットフォーム境界#18/#19: サポート対象範囲はこの範囲に限られます。範囲外での実行は安全保証の範囲外ですが、実行禁止ではありません）。Linux amd64はより古いテスト一式によるエミュレーション証拠のみで、native検証されていません。Linux amd64での継続的インテグレーション実行はプロセス安全性の証拠にはなりません。その他すべてのOSではsupervisor経路はcompileされず、`go`コマンドはGo標準のcontext cancellationを使用するため、この保護はありません（OpenBSD・Solaris・AIXではGo標準ライブラリ自身のcancel/reap競合すら構造的に残ります）。あるプラットフォーム向けにbuildできることは、その安全性の主張ではありません。本番workloadは検証済みプラットフォームで実行してください。

承認済みプラットフォーム境界の5段階分類（build対応は決してプロセス安全性の対応ではなく、エミュレーション合格はnative合格でもありません）:

| 段階 | 対象プラットフォーム | build証拠 | 実行証拠 | プロセス安全性検証 | 境界と既知の制約 |
|---|---|---|---|---|---|
| Native Verified | darwin/arm64（Go 1.27.1）、linux/arm64（Go 1.26.1） | native | native。linux/arm64は検証済みコンテナ内でnative実行 | private supervisor契約を各OSでnative検証済み | プロセス安全性の唯一のサポート対象範囲 |
| Emulated Verified | linux/386、linux/arm、linux/amd64 | クロスビルドしたテストバイナリ（go1.27.1） | エミュレーションのみ。より古い（staleな）テスト一式による | native検証なし。native linux/amd64はNOT RUN | 検証済み範囲外。linux/amd64でのCI実行はプロセス安全性の証拠ではない |
| Cross-Compile Only | darwin/amd64 | クロスコンパイルのみ | なし | なし | コンパイルはコンパイルのみを証明し、実行を証明しない |
| NOT RUN | linux/mips系 | 検証済みセットに含まれず | sigactionレイアウト懸念のためfail-closedで意図的に未実行 | なし | 実行・安全性の主張なし |
| Unsupported for F-03 | windows、freebsd、netbsd、openbsd、dragonfly、illumos、solaris、aix、ios、android、その他すべてのGOOS | build可能な場合がある | `CommandContext`直接経路でのCLI動作のみ（supervisor roleは拒否してexit 126） | なし。標準ライブラリのcancel/reap競合（F-03欠陥クラス）が無緩和。OpenBSD・Solaris・AIXではGo自身のcancel/reap競合も構造的 | プロセス安全性契約の完全な対象外 |

## 開発

```sh
gofmt -l .
go test ./...
go test -race ./...
go test -shuffle=on -count=10 -timeout 30m ./...   # adaptersだけで約10分かかる
go vet ./...
go build ./cmd/stateripple
git status --short   # 未追跡ファイルも確認する（HEADがまだない場合がある）
```

### 継続的インテグレーション

[`.github/workflows/ci.yml`](.github/workflows/ci.yml)は、`main`へのpushとpull request、および手動実行で動きます。検証だけを行います。tokenは読み取り専用（`contents: read`）で、公開処理はなく、使うActionは公式の`actions/checkout`と`actions/setup-go`のみで、どちらもcommit SHAに固定しています。コマンド、timeout、オフライン検査の範囲、初回Release前の必須ゲートは[docs/CI.md](docs/CI.md)（英語）にあります。

- **Go。** 1.26と1.27が対応toolchainであり、CIマトリクス全体です。1.26が最低version（`go.mod`の`go 1.26`）、1.27が現行系列で、1.23〜1.25はGoのセキュリティサポート対象外かつStateRipple v0.1.1以降をビルドできません。`check-latest: true`で各系列の現行セキュリティ修正パッチを選び、実際のversionをログ出力して検証します。すべて実際のtoolchainで実行し、`GOTOOLCHAIN=local`で自動切り替えを防ぎます。
- **Git。** `analyze`を実行するもの（Gitを使うテストを含む）にはGit 2.45以上が必要です。CIは最初のステップで確認し、足りなければ明確に失敗します。versionは数値で比較し、skipはしません。
- **オフライン。** `GOPROXY=off`や`GIT_NO_LAZY_FETCH=1`などはGo/Gitの取得制御であり、ネットワーク遮断ではありません。ビルド済みバイナリは、空のLinux network namespaceの中で、GitもGoも見えない状態にして`simulate`、`help`、`version`、Goldenのhash、終了コードを検証します。実際の`analyze`は別のnamespaceで実行します。
- **実行テストとクロスコンパイル。** CIはLinuxで全テストを、macOS arm64（`macos-15`）ではnetwork namespaceを使わないテスト群を実行します。他OS向けのビルドは、コンパイルできることの確認であり動作の確認ではありません。Windows、BSDでの実行はCIの対象外です。macOSのjobは通常の回帰検証であり、F-03 Runtime certificationではありません。
- **状態。** 現行workflowは1.26/1.27マトリックス、`check-latest`、v0.1.2版数の期待値、Option 2a・RR-06・macOS arm64の各jobを`main`へのpush・pull requestおよび手動`workflow_dispatch`で検証します。Release前に、リリースcommitに紐づく成功Runの記録が必要です。証拠とRelease前チェックリストは[docs/CI.md](docs/CI.md)と[docs/VALIDATION.md](docs/VALIDATION.md)にあります。PR単位のconcurrency取消しは未観測です（追い越されたRunはありません）。

[設計](docs/ARCHITECTURE.md)、[スキーマ](docs/SCHEMA.md)、[検証証拠](docs/VALIDATION.md)を参照してください。Mandalaは開発上の宣言済み必須項目の追跡にだけ使用します。StateRipple本体の依存関係やドメインモデルには含めません。

## 将来の候補

- 今後の0.1.x（信頼性・性能）：base embed解析のstream型`git cat-file --batch`読み取り、ディレクトリ索引を用いたbase embed照合、Git子プロセス数の削減、tracked symlinkとnested fixtureの扱いの改善、`go.mod` `ignore`を考慮したpreflight走査。
- v0.2.0（入力の拡張）：stdinからのSnapshot、Graph/Seedの明示入力、Changed Files Adapter、Git AdapterとGo Adapterの分離、構造化Diagnostics、明示的なcompletenessオブジェクトを持つReport v2、`test_targets`の投影とテスト向け文言を汎用CoreからAdapter側の結果へ移す責務分離。
- それ以降：`ruleset`による複数Ruleの選択、完了基準を宣言する非単調Rule・Conway型Rule、多状態セル、AIエージェント向けの構造化入出力。

上記の項目は候補であり、実装済み機能ではありません。v0.1.2のRuleは1つ（RiskPropagationV1）、入力形式は1つ（Snapshotファイル。stdinは未対応）、Adapterは1つ（Git + Go）です。コード修正、テスト実行、AI API接続、動的プラグインロードは行いません。

## ライセンス

[MIT](LICENSE)、copyright 2026 cottondesu。初期OSS向けの簡潔で許容的なライセンスとして選択しました。
