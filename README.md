# tolo-tenant-management

テナントとイベントを管理する `tolo.tenant.v1.TenantService` と、所属とロール（関係参照）を管理する `tolo.relation.v1.RelationAdminService` を、1 つのプロセスで Service Gateway の背後に提供するサービスである。
仕様は `docs/tenant_management_spec.md` をはじめとする `docs` 配下の文書で定める。

## 開発

### セットアップ

mise を使用して開発環境をセットアップする。

```bash
mise trust
mise install
cp .env.example .env
task proto
```

`.env` は Compose と `task migrate:*` が開発用 PostgreSQL の接続情報（`POSTGRES_USER` / `POSTGRES_PASSWORD` / `POSTGRES_DB`）を読む先で、git 管理外。

### PostgreSQL を使った開発サーバー

Docker Compose で PostgreSQL、golang-migrate によるマイグレーション、および開発サーバーを起動できる。

```bash
docker compose up --build
```

もしくは次を実行すると、同じ構成をデタッチモード（`-d`）で起動する。

```bash
task up:build
```

サーバーは `http://localhost:8080`、PostgreSQL は `localhost:5432` で待ち受ける。
Compose の `migrate` サービスは `Dockerfile` の `migrate` ターゲット（後述の「イメージからマイグレーションを実行する」を参照）をビルドして起動するため、`migrations/` を追加・変更したあとは `--build` 付き（`docker compose up --build` または `task up:build`）で起動し直す。`task up` はイメージを再ビルドしないので、古いマイグレーションのままになる。
アプリケーションは `DATABASE_URL` で接続先を設定する。
ローカルでマイグレーションを実行する場合は、Compose で PostgreSQL を起動してから次を実行する（接続先は `DATABASE_URL` で上書きできる）。

```bash
# マイグレーションを適用
task migrate:up
# 新しいマイグレーションを作成（up/down のペアを生成）
task migrate:create -- <migration_name>
# 1 つ前にロールバック
task migrate:down
```

### トレースの確認（Jaeger）

監視スタックはオーバーライドファイル `compose.o11y.yml` を重ねたときだけ有効になる。
Jaeger が起動し、`server` に OTLP エクスポート用の環境変数（`OTEL_EXPORTER_OTLP_ENDPOINT` など）がセットされる。

```bash
docker compose -f compose.yml -f compose.o11y.yml up --build
```

もしくは次を実行すると、同じ構成をデタッチモード（`-d`）で起動する。

```bash
task up:build:o11y
```

Jaeger UI は `http://localhost:16686` で待ち受ける。

### connect-es の生成

connect-es の生成（`task proto:gen:es`）はリリース時に CI で行う。
ローカルで実行する場合は `clients/connect-es` の依存（`npm i`）を導入する必要がある。

### 環境変数

サーバー（`cmd/server`）が読む環境変数は次のとおりである。

| 環境変数 | 既定値 | 意味 |
|---|---|---|
| `DATABASE_URL` | なし（必須） | PostgreSQL の接続先。未設定ならサーバーは起動しない |
| `SERVER_ADDR` | `:8080` | HTTP サーバーの待ち受けアドレス |
| `LOG_LEVEL` | `info` | ログに出力する最小レベル。`debug`／`info`／`warn`（`warning` も同義）／`error`／`critical` を取り、未知の値ならサーバーは起動しない |
| `INTERNAL_JWKS_URL` | `http://gateway:8080/.well-known/jwks.json` | 内部 JWT の署名鍵を取得する JWKS エンドポイント |
| `INTERNAL_JWT_ISSUER` | `service-gateway` | 内部 JWT に要求する `iss`。Service Gateway の発行者識別子に合わせる |
| `INTERNAL_JWT_AUDIENCE` | `tolo-tenant-management` | 内部 JWT に要求する `aud` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | なし | OTLP/HTTP のエクスポート先 |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | なし | トレース専用の OTLP エクスポート先 |
| `OTEL_SERVICE_NAME` | `tolo-tenant-management` | トレースが報告する `service.name` |
| `GOOGLE_CLOUD_PROJECT` | なし（未設定可） | 設定するとログの `logging.googleapis.com/trace` を `projects/<project>/traces/<trace_id>` 形式にし、Cloud Logging でトレースと相関させる |

OTLP のエクスポート先がどちらも未設定の場合、トレースは no-op のまま起動する。
そのほかの OTLP 用の環境変数（ヘッダー、TLS、タイムアウトなど）はエクスポータ自身が解釈する。
`DATABASE_URL` は `task migrate:*` でも参照し、未設定の場合は `compose.yml` の PostgreSQL を指す既定値を使う。

### ログ

ログは標準出力へ 1 行 1 件の JSON で書き出し、Cloud Logging がそのまま解釈する構造化フォーマット（`severity`、`message`、`time`）に合わせている。
トレースが有効なリクエストでは、その文脈からトレース ID とスパン ID を自動で読み取り、`logging.googleapis.com/trace` などのフィールドとして各レコードに付与する。
このハンドラは `internal/logging` が提供し、最小レベルは `LOG_LEVEL`、トレースの相関先プロジェクトは `GOOGLE_CLOUD_PROJECT` で指定する。
`message` や `severity` のような予約キーと同じ名前の属性は、値が上書きされないように `attr_` 接頭辞付きで出力する。
`net/http` と OpenTelemetry が内部で出すログも同じハンドラに流すので、サーバーのログはこの 1 系統にまとまる。

### テスト用内部 JWT の生成

`internal-jwt-handling` の `jwtgen` CLI は ES256 の鍵ペアを生成し、内部 JWT と対応する公開 JWKS を JSON で出力する。
`go.mod` の `tool` に登録してあるので `go tool jwtgen` で実行できる。

```bash
go tool jwtgen -issuer service-gateway -audience tolo-tenant-management -tenant-public-id 0123456789abcdef -scope events.read
```

`-token-use` は `tenant_access`（既定）、`event_access`、`registration`、`service` を取る。
`tenant_access` では `-tenant-public-id`（ランダムな 16 文字 hex）と `-scope` が必須、`registration` では `-scope` が必須である。
`service` は既定でマシン起点（`scope`、`src_jti`、`tenant_id` を持たない）として生成し、`-origin-sub <user_id>` を指定するとユーザー起点（`scope`、`src_jti`、`origin_sub` を持ち、`-tenant-public-id` で `tenant_id` を付与できる）になる。
いずれの場合も `txn` には UUIDv7 を自動で付与する。
そのほかのフラグは `-ttl`（既定 2 分）、`-kid`（既定 `test-key`）、`-subject`、`-txn`（`service` のみ）である。
`-issuer` の既定は `service-gateway`、`-audience` に既定はなく、`tolo-tenant-management` を明示する。

```bash
# マシン起点の service トークン
go tool jwtgen -issuer service-gateway -audience tolo-tenant-management -token-use service
# ユーザー起点の service トークン（テナント文脈付き）
go tool jwtgen -issuer service-gateway -audience tolo-tenant-management -token-use service -origin-sub user-1 -scope events.read -tenant-public-id 0123456789abcdef
```

出力された `jwks` を Service Gateway の JWKS スタブとして公開すると、出力された `token` を結合テストに利用できる。
サービスのテストもこの CLI と同じ生成ロジック（`internal-jwt-handling/jwtgen`）を使用する。

### 結合テスト

プロセス全体の結合テストは `internal/infra/connect` に置く（`integration_test.go` が基盤、`tenant_integration_test.go`／`relation_integration_test.go` が各サービスの RPC）。
`cmd/server` と同じ配線で TenantService と RelationAdminService を 1 つのハンドラに載せ、testcontainers で起動した PostgreSQL と、テストが鍵を追加できる JWKS スタブを共有して、実際の HTTP 経由で両サービスを呼び出す。
各サービスの `infra/connect` パッケージには、エラー変換や proto 変換のようなそのパッケージ固有のロジックの単体テストだけを置く。

## 認証と認可

### 内部 JWT の検証

Service Gateway が発行した内部 JWT を Authorization ヘッダーで受け付ける。
サービス側では ES256 の署名、`kid`、`iss`、`aud`、`exp`／`nbf`、`token_use`、scope を検証する。
検証は `internal-jwt-handling` に委ね、`jwks.Cache`（鍵の取得とキャッシュ）と `verifier.Verifier`（署名とクレームの検証）を、このプロセスが提供するすべてのサービスの認証・認可 interceptor で共有する。

```text
Authorization: Bearer <Service Gateway 発行の内部 JWT>
```

JWKS の取得先は `INTERNAL_JWKS_URL`、`iss`／`aud` の期待値は `INTERNAL_JWT_ISSUER` と `INTERNAL_JWT_AUDIENCE` で設定する（既定値は「環境変数」）。
取得した鍵は 5 分間キャッシュし、未知の `kid` を受信した場合は直ちに再取得する。
再取得には 30 秒のレート制限を設け、直近の再取得から 30 秒未満で受信した未知の `kid` は再取得せずに検証を失敗させる（キャッシュの TTL 切れはレート制限に関わらず再取得する）。
1 回の再取得は最大 3 回まで試行し、接続失敗・タイムアウト・5xx・429 のときだけ 100ms、200ms 待って再試行する（それ以外の応答、JSON の不正、鍵の変換失敗は再試行せずに失敗させる）。
すべての試行が失敗した場合は 5 秒間のクールダウンを設け、その間の再取得は試みずに直前のエラーで失敗させる（キャッシュが TTL 内で `kid` が既知であれば、クールダウン中も検証は通る）。
検証鍵を解決できずに終わった場合（JWKS の取得失敗、クールダウン中）は `unavailable` を返し、未知の `kid`・署名の不正・期限切れのようなトークン側の不備は `unauthenticated` を返す。

クレーム構造は `docs/internal_jwt.md` で定める。
すべての内部 JWT に `sub`、`client_id`、`jti`、`iat`／`nbf`／`exp`、`token_use`、`txn` を要求し、`token_use` ごとに次を追加で要求する。
`txn` と `origin_sub` は監査とトレース用で、認可判定には使わない。

| `token_use` | 追加で要求するクレーム |
|---|---|
| `tenant_access` | `scope`、`src_jti`、`tenant_id` |
| `event_access` | `scope`、`src_jti`、`tenant_id`、`event_id` |
| `registration` | `scope`、`src_jti`（`tenant_id`／`event_id` を持たない） |
| `service`（ユーザー起点） | `scope`、`src_jti`、`origin_sub`（`tenant_id`／`event_id` は文脈トークンから引き写された場合のみ） |
| `service`（マシン起点） | なし（`scope`、`src_jti`、`origin_sub`、`tenant_id`、`event_id` のいずれも持たない） |

### 識別子とテナントの突合

proto の `tenant_id`／`event_id` はいずれも公開 ID（ランダムな 16 文字 hex）で、内部主キー（UUIDv7）は外に出ない。
`tenant_access` の内部 JWT には `tenant_id` クレームが必須で、その値も同じ公開 ID である。

```text
{"tenant_id":"<tenant public ID: 16-character hex>"}
```

テナント配下を対象にする RPC（`CreateEvent`、`ListEvents` など）はリクエストの `tenant_id` で対象を指定し、サービスはクレームの `tenant_id` と突合する。
不一致は `permission_denied`、`tenant_id` の欠落は `invalid_argument` を返す。
イベントを対象にする RPC（`TransitionEventStatus`、`UpdateEvent`）は、読み込んだイベントの所属テナントをクレームと突合する。

サービス間の参照系 RPC は境界の扱いが異なる。
`GetEvent` は `service` トークンとテナント文脈を要求する。テナント文脈はトークンの `tenant_id` クレームで、クレームのないマシン起点のトークンではリクエストの `tenant_id` を使う。どちらもなければ `unauthenticated`、両方あって食い違うか、イベントの所属テナントと不一致なら `permission_denied` を返す。

### RPC ごとの認可

どちらのサービスも proto の policy annotation（`authz.v1.auth_policy`）で RPC ごとの公開面と要求 scope を宣言する。
生成物は procedure ごとの policy 表（`<Service>Policies`）で、`internal-jwt-handling/interceptor` がこれを読んで内部 JWT を検証し、`token_use` と宣言された scope を突合する。
既定の `token_use` は `AUTH_LEVEL_AUTHENTICATED` が `tenant_access`、`AUTH_LEVEL_INTERNAL` が `service` で、これと異なる RPC は proto の `token_uses` で宣言する（`ClaimTenantOwnership` の `registration`）。
`service` トークンの scope は再発行元の権限を表すもので呼び出し元サービスの権限ではないため、scope の検査は行わない。

| RPC | サービス | 公開面 | 要求する `token_use` | 要求 scope |
|---|---|---|---|---|
| StartTenantRegistration | `TenantService` | 未認証（`AUTH_LEVEL_PUBLIC`） | なし | なし |
| ClaimTenantOwnership | `TenantService` | 認証済み | `registration` | `tenant.join` |
| ResolveTenantSubdomain | `TenantService` | 未認証（`AUTH_LEVEL_PUBLIC`） | なし | なし |
| GetTenant | `TenantService` | 認証済み | `tenant_access` | `tenant.read` |
| ChangeTenantContract、ArchiveTenant | `TenantService` | 認証済み | `tenant_access` | `tenant.write` |
| CreateEvent、TransitionEventStatus、UpdateEvent | `TenantService` | 認証済み | `tenant_access` | `events.manage` |
| ListEvents | `TenantService` | 認証済み | `tenant_access` | `events.read` |
| GetEvent | `TenantService` | 内部（`AUTH_LEVEL_INTERNAL`） | `service` | なし |
| AddTenantMember | `RelationAdminService` | 内部（`AUTH_LEVEL_INTERNAL`） | `service` | なし |
| ChangeTenantRole、GrantEventRole、RevokeRole | `RelationAdminService` | 認証済み | `tenant_access` | `tenant.write` |
| ListMemberships | `RelationAdminService` | 認証済み | `tenant_access` | `tenant.read` |
| CreateTenantInvitation、ListTenantInvitations、RevokeTenantInvitation | `RelationAdminService` | 認証済み | `tenant_access` | `tenant.write` |
| AcceptTenantInvitation | `RelationAdminService` | 認証済み | `registration` | `tenant.join` |

### 管理系書き込みの現在権限確認

管理系の書き込み 6 RPC（`ArchiveTenant`、`ChangeTenantContract`、`CreateTenantInvitation`、`ChangeTenantRole`、`GrantEventRole`、`RevokeRole`）は、JWT の scope 検証に加えて、呼び出し元自身の現在の所属とロールを書き込みと同じ DB トランザクション内で読み直す（`docs/tenant_management_spec.md` の「管理系書き込みの現在権限確認」）。
`scope` はトークン発行時点で与えられた権限しか表さないため、剥奪や降格はトークンの期限切れを待たずにこの再確認で反映する。
確認時に呼び出し元の所属行を `FOR SHARE` でロックするため、確認から書き込みの確定までの間に剥奪や降格が割り込むことはない。
関係参照側の 4 RPC は、同じトランザクションの冒頭でテナント単位のアドバイザリロック（`pg_advisory_xact_lock`）を取得して同一テナントの所属書き込みを直列化するため、複数の管理者が互いを同時に剥奪、降格してもデッドロックしない。
所属が存在しない場合、または現在のロールが `tenant.write` を発行できない場合は `permission_denied` を返す。
テナント側の `ArchiveTenant` と `ChangeTenantContract` はこの確認を `application.CurrentPermissionChecker` ポートを通じて行い、関係参照側の `Authorizer`（`internal/relation/application/authorizer.go`）がこれを実装する。
参照系 RPC は、`ListEvents` を除いて再確認せず、トークンの scope のみに依存する。

### エラー

内部エラーは `internal` と固定メッセージ `internal error` だけを返し、原因はサーバー側のログにのみ記録する。
そのログは `message` が `internal error`、`error` 属性が原因という構造化レコードで、トレースが有効なときはトレースのフィールドも付く（「ログ」を参照）。
クライアント都合の中断と締め切り超過は `canceled`／`deadline_exceeded` として返し、サーバー側のログには記録しない。
エラーメッセージには内部主キー（UUIDv7）、テナント名、ユーザー ID を含めない。
`connectrpc.CodeInternal` の直接使用は golangci-lint の `forbidigo` で禁止しており、許可するのは `internal/infra/connect` の `InternalError` の中だけである。

## テナントとイベント

### オンボーディング

テナントは未認証の仮登録と、認証済みユーザーによる所有権取得の二段階で作成する（`docs/tenant_management_spec.md` の「オンボーディング」）。

1. `StartTenantRegistration`（未認証）が `pending_owner` のテナントを作成し、所有権取得トークンの平文をこの応答でのみ返す。
   永続化するのは SHA-256 ハッシュだけで、トークンの有効期限は既定 1 時間（`application.DefaultOwnershipClaimTTL`）である。
   `contract_plan` の欠落は `invalid_argument` で拒否する。
2. `ClaimTenantOwnership`（`registration` トークン、scope `tenant.join`）が、対象が期限内の `pending_owner` であることとトークンのハッシュ一致を検証し、内部 JWT の `sub` をオーナーとして所属させ、`owned` へ遷移させ、要求の `subdomain` をサブドメイン名として確定し、トークンを消費する。
   これらは 1 つの DB トランザクションで確定する。
   サブドメイン名が既に使われている場合は `already_exists` を返し、トランザクションを取り消すのでトークンは消費しない。
   呼び出し側は同じトークンで別の名前を指定して再試行できる。
3. 以降は `tenantId` 指定で再認可した `tenant_access` でテナント配下を操作する。

`pending_owner` のテナントは `ClaimTenantOwnership` 以外のテナント配下の RPC（`CreateEvent`、`ListEvents` など）を `failed_precondition` で拒否する。
期限切れの `pending_owner` は次の `StartTenantRegistration` の際に物理削除する。
テナント名は表示用で、重複を許す。
トークンの不正、期限切れ、使用済みはいずれも `permission_denied` で、理由は区別しない。

### サブドメイン名

サブドメイン名は、Web がホスト名からテナントを決めるための識別子で、テナント名とは別に持つ（`docs/tenant_management_spec.md` の「サブドメイン名」）。
英小文字、数字、ハイフンからなる 63 文字以内の名前で、先頭と末尾にはハイフンを置けない。
16 文字の hex（公開 ID と紛らわしい）、3 文字目と 4 文字目がともにハイフンの名前（`xn--` を含む）、予約語の `www`、`api`、`admin`、`s` の後に数字だけが続く名前（プレビュー環境のスロット）は拒否する。
規則に合わない名前と空の名前は `invalid_argument` を返す。

サブドメイン名は所有権取得で確定する。`owned` のテナントは必ず持ち、`pending_owner` のテナントは持たない。
確定後は変更できない。
アーカイブ済みのテナントのサブドメイン名も含めて一意とし、一度使った名前をほかのテナントには使わせない。
スキーマでは `tenants.subdomain` の一意制約（`tenants_subdomain_key`）と、`owned` のテナントだけがサブドメイン名を持つことを保証する検査制約（`tenants_subdomain_check`）で担保する。

`ResolveTenantSubdomain`（未認証）はサブドメイン名を持つテナントの公開 ID（`tenant_id`）だけを返す。
Web はこれでホスト名からテナントを決める。
アーカイブ済みのテナントも返し、テナント名、所有状態、アーカイブの有無は返さない。
空の名前は `invalid_argument`、どのテナントも持たない名前（規則に合わない名前を含む）は `not_found` を返す。

`GetTenant` は `tenant_access` の内部 JWT と scope `tenant.read` を要求し、JWT の `tenant_id` と一致するテナントを返す。
管理 UI はこれでテナント名を表示する。
アーカイブ済みのテナントも返す。

### 契約変更とアーカイブ

`ChangeTenantContract` と `ArchiveTenant` はいずれも `tenant_access` の内部 JWT と scope `tenant.write` を要求する。
`ChangeTenantContract` は契約プランを変更し、`contract_plan` の欠落は `invalid_argument` で拒否する。
`ArchiveTenant` は論理削除で、テナントは識別子、名前、サブドメイン名、イベント（状態は変えない）、所属をそのまま保持する。
アーカイブ後はそのテナント配下の書き込み RPC を `failed_precondition` で拒否し、参照（`GetTenant`、`GetEvent`、`ListEvents`、`ListMemberships`）はそのまま利用できる。

どちらの RPC も、JWT の scope 検証に加えて呼び出し元の現在権限を確認する（「管理系書き込みの現在権限確認」）。
`pending_owner` のテナントへの操作は `failed_precondition`、存在しないテナントは `not_found` で拒否する。

### イベントの作成

`CreateEvent` はイベントの作成と同じ DB トランザクションで、作成者に作成者の現在のテナントロールと同じイベントロールを付ける（`docs/tenant_management_spec.md` の「イベント」）。
作成者の所属は同じトランザクションの中で `FOR SHARE` でロックして読み直すため、所属の剥奪やテナントロールの変更は付与の確定を待ってから反映される。
作成者がテナントに所属していない場合は、イベントを作らずに `failed_precondition` を返す。
作成と付与は同時に確定するので、作成の直後から `ListMemberships` と所属参照の HTTP API が作成者のイベントロールを返す。

### イベントの状態遷移、変更、一覧

`TransitionEventStatus` が許容する状態遷移は次の 8 つだけで、自状態への遷移を含むそれ以外はすべて `failed_precondition` で拒否する（`docs/tenant_management_spec.md` の「イベント」）。

| from → to | 意味 |
|---|---|
| draft → open | イベントを公開する |
| draft → archived | 作成した draft を破棄する |
| open → locked | 受付を締め切る |
| locked → open | 締め切りを解除する |
| locked → closed | イベントを終了する |
| closed → open | 終了したイベントを再開する |
| closed → archived | 終了したイベントを論理削除する |
| archived → closed | 論理削除を取り消す |

draft はそのままアーカイブでき、これは作成した draft を破棄する経路である。
アーカイブからの復元は `archived → closed` のみで、draft へは戻らない。

`UpdateEvent` は、イベントの名前、会場名、開始時刻、終了時刻をまとめて置き換える。
要求で省いた会場名と時刻は未設定に戻し、名前を省くと `invalid_argument` を返す。
アーカイブ済みのイベントは変更できない。

`TransitionEventStatus` と `UpdateEvent` を呼び出せるのは、オーナーと、対象イベントのイベントロールを持つスタッフだけである。
それ以外は `permission_denied` で拒否する。

`ListEvents` は、オーナーにはテナント配下のすべてのイベントを、スタッフにはイベントロールを持つイベントだけを、作成順（内部主キーの UUIDv7 順）に返す。
アーカイブ済みイベントは既定では返さず、`include_archived` を指定したときだけ含める。
返却件数の上限は 1000 件（`repository.MaxListEvents`）で、ページングは設けない。

## 関係参照（所属とロール）

### パッケージ境界とポート

所属とロールは `internal/relation` 配下で管理し、テナント側（`internal/tenant/domain`、`internal/tenant/application`）とはパッケージを分ける。
テナント側は `internal/relation` を直接参照せず、自身が宣言する `application.MembershipWriter` と `application.CurrentPermissionChecker` の 2 つのポートを通じてのみ関係参照側に到達する。
`MembershipWriter` は `ClaimTenantOwnership` のオーナー所属の書き込みと、`CreateEvent` が作成者にイベントロールを付けるときに使う。
`CurrentPermissionChecker` は管理系書き込みの現在権限確認と、`CreateEvent` が作成者の現在のテナントロールを読むとき、`ListEvents`、`TransitionEventStatus`、`UpdateEvent` が呼び出し元の現在の所属とロールを読むときに使う。
前者は `internal/relation/infra/db` の所属リポジトリが、後者は `internal/relation/application` の `Authorizer` が実装する。
所属リポジトリはテナント側と同じ接続プールと context 上のトランザクションを共有するため、オーナー所属と `owned` への遷移は同時に確定する。
関係参照側は、公開 ID の解決と書き込み可否を決めるテナントの状態（`pending_owner`、アーカイブ済み）の判定のために、テナント側のリポジトリを読み取り専用で参照する。
テナント側・関係参照側のどちらにも属さないプロセス共通の基盤は `internal/infra` に置く。
`internal/infra/db` は接続プールの生成（`Open`）と context に載せるトランザクション（`RunInTransaction`／`Executor`）を、`internal/infra/connect` は内部 JWT の検証・トレース・`/healthz`・`Mount`／`AuthInterceptor`／`InternalError` を提供する（検証そのものの中核は `internal-jwt-handling` にある）。
両モジュールのリポジトリとトランスポートはこれらを同じ形で利用し、互いのインフラ層を参照しない。

### スキーマとロール

- スキーマ: `tenant_memberships`（テナント×ユーザーで一意）と `event_roles`。`event∈tenant` は `events (id, tenant_id)` への複合外部キー、`event-role⇒tenant-role` は `tenant_memberships` への外部キーで担保し、所属の削除はイベントロールへ連鎖する
- ロール: `owner`／`staff`。`admin` は予約値で付与できない
- リポジトリは内部 ID で所属を扱い、公開 ID は読み出し時に結合して付与する

### RelationAdminService

`tolo.relation.v1.RelationAdminService`（`proto/tolo/relation/v1/relation.proto`）は TenantService と同じプロセスで配信し、内部 JWT の token verifier とトレースの interceptor を共有する。
プロセスのハンドラは `internal/infra/connect` の `NewHandlerWithJWTSettings` が組み立て、各サービスは自身の `infra/connect` パッケージが返す `Mount`（`tenantconnect.Mount`／`relationconnect.Mount`）で同じ手順で登録される。
認証・認可の interceptor は共有せず、サービスごとに自身の生成 policy 表（`tenantv1connect.TenantServicePolicies`／`relationv1connect.RelationAdminServicePolicies`）を `AuthInterceptor` に渡して組み立てる。
`AddTenantMember` は `service`、`AcceptTenantInvitation` は `registration`、ほかの RPC は `tenant_access` を要求する。
`AcceptTenantInvitation` 以外は、リクエストの `tenant_id`（`GrantEventRole` とイベント指定の `RevokeRole` はイベントの所属テナント）をクレームと突合する。

| RPC | 要求 scope | 主な応答コード |
|---|---|---|
| AddTenantMember | なし | 重複した所属、アーカイブ済みまたは `pending_owner` のテナントは `failed_precondition`、`ROLE_ADMIN` は `invalid_argument`、存在しないテナントは `not_found` |
| ChangeTenantRole、GrantEventRole、RevokeRole | `tenant.write` | 重複した所属、所属のないイベントロール、アーカイブ済みまたは `pending_owner` のテナントとイベントは `failed_precondition`、`ROLE_ADMIN` は `invalid_argument`、存在しない所属、テナント、イベントは `not_found` |
| ListMemberships | `tenant.read` | `tenant_id` 指定はそのテナントの全所属、`user_id` 指定は認証テナント内のそのユーザーの所属のみ（他テナントの所属は返さない）。アーカイブ済みテナントも参照できる |

`AddTenantMember` 以外の書き込み 3 RPC は、JWT の scope 検証に加えて呼び出し元の現在権限を確認する（「管理系書き込みの現在権限確認」）。

### 所属参照の HTTP API

内部 JWT を持たない呼び出し元（想定は IdP）向けに、所属参照を素の HTTP でも提供する。
`internal/relation/infra/httpapi` が提供し、`relationhttpapi.Mount` で Connect のサービスと同じハンドラ・同じポート（`SERVER_ADDR`）に登録する。

| メソッドとパス | パスパラメータ |
|---|---|
| `GET /tenants/{tenant_id}/users/{user_id}/memberships` | `tenant_id`、`user_id` |

```
GET /tenants/0123456789abcdef/users/user-1/memberships
```

`tenant_id` と `user_id` はどちらも必須で、クエリではなくパスで表すため省略できない。
どちらかを欠いたパスはこのルートに一致せず、ハンドラに届く前に mux が 404 を返す。

テナント境界はトークンではなくリクエストの `tenant_id` が定める。
ハンドラは `tenant_id` を `tenantctx.WithTenantPublicID` で context に束縛し、以後は Connect 経路とまったく同じ `ListMemberships`（`user_id` フィルタ）が答える。
検証済み JWT の `tenant_id` クレームがある場合はそちらが優先されるため、束縛が認証済み呼び出しのテナントを広げることはない。

したがって、指定したテナント内のそのユーザーの所属だけが返り、同じユーザーが他のテナントに持つ所属は返らない（リポジトリの行ごとの所有確認も同じ束縛を読む）。
イベントロールも指定テナント内のものに限られる。
そのユーザーがテナントに所属していない場合は 404 ではなく、空の配列を伴う 200 を返す。
読み取りのため、アーカイブ済みテナントも参照できる。

応答（200、`Content-Type: application/json; charset=utf-8`）。識別子はすべて公開 ID で、`memberships` と `event_roles` は 0 件でも `null` ではなく `[]` を返す。
`memberships` の要素は 0 件または 1 件になる。

```json
{
  "memberships": [
    {
      "user_id": "user-1",
      "tenant_id": "0123456789abcdef",
      "tenant_role": "owner",
      "event_roles": [{ "event_id": "fedcba9876543210", "role": "staff" }]
    }
  ]
}
```

エラーは `{"error": "..."}` の形で返す。

| 状態 | ステータス |
|---|---|
| 存在しないテナント、ルートに一致しないパス | 404 |
| パスセグメントが空白のみ | 400 |
| タイムアウト | 504 |
| その他の内部エラー | 500（原因はサーバーログにのみ出力し、本文は `internal error` 固定） |

内部 JWT の検証も scope の確認もせず、`tenant_id` で指定されたテナントの所属をそのまま返す。
テナント境界は保たれるが、呼び出し元がそのテナントの関係者であることは確認していない。
到達できるのは想定した呼び出し元だけになるよう、ネットワーク（VPC・ファイアウォール）または前段のゲートウェイで制限すること。

### 登録許可の照会の HTTP API

IdP は `tenant.join` の認可を続ける前に、招待トークンまたは所有権取得トークン（登録許可）が認可要求のテナントで有効かを照会する（ADR-0139）。
この照会も `relationhttpapi.Mount` が所属参照と同じハンドラ・同じポートに登録する。

| メソッドとパス | パスパラメータ |
|---|---|
| `POST /tenants/{tenant_id}/registration-grants/verify` | `tenant_id` |

本文は JSON のオブジェクトで、`invitation_token` と `ownership_claim_token` のちょうど 1 つを空でない文字列で持つ。
キーは認可要求のパラメータ名と同じである。
トークンは URL に載せない。

```
POST /tenants/0123456789abcdef/registration-grants/verify
Content-Type: application/json

{"invitation_token": "<招待トークン>"}
```

判定はステータスではなく本文の `valid` で返す。
応答は 200（`Content-Type: application/json; charset=utf-8`、`Cache-Control: no-store`）である。

```json
{"valid": true}
```

- 招待トークンは、指定したテナントの招待のトークンのハッシュと一致し、招待が期限内で、受諾も取り消しもされておらず、テナントが `owned` かつアーカイブされていないときに有効とする
- 所有権取得トークンは、指定したテナントが期限内の `pending_owner` で、所有権取得トークンのハッシュと一致するときに有効とする
- 無効の理由は区別しない。存在しないテナントにも 404 ではなく `{"valid": false}` を返す
- 照会はトークンを消費せず、行のロックも取らない。消費は `AcceptTenantInvitation` と `ClaimTenantOwnership` が行う

| 状態 | ステータス |
|---|---|
| 有効または無効（存在しないテナントを含む） | 200 |
| 本文が JSON でない、未知のキーがある、後続のデータがある、4 KiB を超える | 400（`request body is malformed`） |
| トークンが両方ある、どちらもない、空文字列である | 400（`exactly one of invitation_token and ownership_claim_token is required`） |
| `tenant_id` が空白のみ | 400 |
| タイムアウト | 504 |
| その他の内部エラー | 500（原因はサーバーログにのみ出力し、本文は `internal error` 固定） |

`valid` を真偽値で持つ 200 だけが判定である。
呼び出し元は、それ以外の応答（ルートに一致しない 404 を含む）を照会の失敗として扱う。
本文とトークンはログに出さない。
到達の制限は所属参照と同じく、ネットワークまたは前段のゲートウェイで行う。

## 仕様文書

- `docs/tenant_management_spec.md`: 本サービスの入出力仕様。TenantService と RelationAdminService の RPC 一覧と振る舞いを定める
- `docs/tenant_context.md`: テナントコンテキストのドメインイベントと RPC の対応
- `docs/tenant_domain.md`: テナントコンテキストの責務とドメインモデル
- `docs/auth_context.md`: 認証・認可コンテキストのドメインイベントと入出力の対応
- `docs/auth_domain.md`: 認証・認可コンテキストの責務とドメインモデル。関係参照が所属とロールを読み書き所有する
- `docs/internal_jwt.md`: 内部 JWT の構造。`token_use`、scope、公開面の 3 軸とクレームを定める
- `docs/service_gateway.md`: Service Gateway の入出力仕様。外部資格情報の検証と内部 JWT への変換
- `docs/service_map.md`: サービス間の関係と主要なやり取りの図
- `docs/service_transport.md`: サービス間経路の到達制御。Cloud Run の ingress と IAM、Compose のネットワーク構成、呼び出し元の識別

## イメージからマイグレーションを実行する

`Dockerfile` の `migrate` ターゲットは golang-migrate CLI のイメージに `migrations/` を `/migrations` として同梱したものである。
リポジトリを clone しなくても、このイメージだけで DB マイグレーションを実行できる。
`ENTRYPOINT` は `migrate -path /migrations` なので、利用者は接続先とコマンドだけを引数として渡す。

ローカルでビルドする場合は次のとおりである。

```bash
docker build --target migrate -t tolo-tenant-management-migrate .
```

適用は `-database` に接続先を、続けてコマンドを渡す。

```bash
docker run --rm --network host tolo-tenant-management-migrate -database "$DATABASE_URL" up
```

公開イメージは `ghcr.io/pj-hoakari/tolo-tenant-management-migrate` で、サーバーのイメージと同じバージョンタグを付ける。

```bash
docker run --rm --network host ghcr.io/pj-hoakari/tolo-tenant-management-migrate:<version> -database "$DATABASE_URL" up
```

そのほかのコマンドも同じ形で渡す。

```bash
# 現在のバージョンを確認
docker run --rm --network host ghcr.io/pj-hoakari/tolo-tenant-management-migrate:<version> -database "$DATABASE_URL" version
# 1 つ前にロールバック
docker run --rm --network host ghcr.io/pj-hoakari/tolo-tenant-management-migrate:<version> -database "$DATABASE_URL" down 1
```

golang-migrate CLI は接続先を環境変数からは読まないため、`-database` は必ず引数で渡す。
`--network host` はコンテナからホスト上の PostgreSQL に接続するための指定であり、接続先がホスト外にあるなら不要である。

## proto アーティファクトの利用

`.proto` は [ORAS](https://oras.land) で OCI アーティファクト化され、GitHub Container Registry に公開される。
アーティファクト名は `ghcr.io/<owner>/<repo>-proto` である。

### 取得（pull）

[ORAS CLI](https://oras.land/docs/installation) が必要である。

```bash
# 出力先ディレクトリに proto を展開（ディレクトリ構造が復元される）
oras pull ghcr.io/pj-hoakari/tolo-tenant-management-proto:latest -o proto

# 例: proto/tolo/tenant/v1/tenant.proto として展開される
```

取得した `.proto` は `buf` や `protoc` の入力としてそのまま利用できる。
