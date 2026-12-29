# GoatBase

Supabase'in self-hosted sürümünün Go ile yeniden yazımı: aynı API'ler, aynı Studio ekranları, aynı `.env` dosyası. On bir konteyner yerine iki tane çalışır: tek bir Go programı ve `supabase/postgres`.

GoatBase bağımsız bir projedir; Supabase ile bağlantısı yoktur.

## Kurulum

Gerekenler: Docker (Compose eklentisiyle), `git`, `openssl`.

```sh
git clone https://github.com/boracomet/goatbase.git && cd goatbase
sh docker/setup.sh          # goatbase-project klasörünü, anahtarları ve imajı oluşturur
cd goatbase-project
sh run.sh start
sh run.sh secrets           # panel parolası ve API anahtarları
```

Panel `http://localhost:8000` adresinde açılır. `setup.sh` Linux'ta eksik paketleri de kurar; macOS'ta ya da Docker zaten kuruluysa `--skip-deps` ekleyin.

| Komut | İşi |
|---|---|
| `sh run.sh start` / `stop` / `status` / `logs` | Servisleri yönetir |
| `sh run.sh config add functions` | Edge Functions'ı açar (resmî `edge-runtime`) |
| `sh run.sh config add caddy` veya `nginx` | `PROXY_DOMAIN` için HTTPS |
| `sh run.sh config add pgbouncer` | Bağlantı havuzu |
| `sh run.sh config add rustfs` | Dosyaları S3 uyumlu depoda tutar |
| `sh run.sh config add sqlite` | PostgreSQL yerine SQLite; ilk başlatmadan önce ([ayrıntılar](#sqlite-modu)) |
| `sh update.sh` | Yeni sürüme geçirir |
| `sh reset.sh` | **Tüm verileri siler** |

## Supabase'den taşıma

Bulut ya da self-hosted bir Supabase projesi yeni kurulmuş bir GoatBase'e tek komutla gelir. Kaynak yalnızca okunur.

```bash
export SOURCE_DB_URL='postgresql://postgres.<proje>:<şifre>@<bölge>.pooler.supabase.com:5432/postgres'
export SOURCE_API_URL='https://<proje>.supabase.co'
export SOURCE_SERVICE_KEY='<service_role anahtarı>'
sh run.sh import
```

Taşınanlar: roller, şema, veriler, kullanıcılar (şifreleri ve oturumlarıyla), RLS kuralları, trigger'lar, cron işleri, Vault, migration geçmişi ve Storage dosyaları. Veritabanı kısmı tek transaction'dır: hata olursa hiçbir şey değişmez. Dosya kopyalama yarıda kalırsa `sh run.sh import -files-only` kaldığı yerden sürer. Cron işleri iki yerde birden çalışmasın diye duraklatılmış gelir.

Elle yapılacaklar: `supabase/functions` klasörünü `volumes/functions` içine kopyalamak, giriş sağlayıcılarını ve SMTP ayarlarını `.env` dosyasına yazmak, veritabanı rollerinin şifrelerini yeniden vermek.

## Migration'lar

Supabase CLI doğrudan çalışır:

```bash
supabase db push --remote='postgresql://postgres:<şifre>@127.0.0.1:5432/postgres'
```

CLI olmadan da olur: dosyaları `volumes/migrations` içine koyup `sh run.sh migrate` çalıştırın. İkisi aynı geçmiş tablosunu kullanır, karışık kullanılabilir.

## SQLite modu

Küçük projeler için: PostgreSQL konteyneri olmadan tek program, tek veritabanı dosyası. Auth, REST, Storage, Realtime ve panel aynı adreslerde çalışır; `supabase-js` değişmez.

```bash
sh run.sh config add sqlite
sh run.sh start
```

Docker olmadan `.env` dosyasına `GOATBASE_DB=sqlite` ekleyip programı çalıştırmak yeter. Veritabanı `GOATBASE_DATA_DIR` klasöründeki `goatbase.db` dosyasıdır.

Bilmeniz gerekenler:

- **RLS'i SQLite değil GoatBase uygular.** `create policy` aynı biçimde yazılır ama yalnızca sütunlar, karşılaştırmalar, `and`/`or`/`not`, `in`, `like`, `auth.uid()`, `auth.role()`, `auth.jwt()` ve alt sorgular desteklenir. Çevrilemeyen kural oluşturulurken reddedilir.
- RLS'i kapalı bir tablo, `grant` ile açılana kadar API'ye kapalıdır.
- SQL, SQLite'ın lehçesidir. Var olan bir sütunun türü, varsayılanı ya da anahtarı değiştirilemez.
- Yoktur: veritabanı fonksiyonları (RPC), GraphQL, eklentiler, roller, Edge Functions, tam metin araması, OAuth, SAML, MFA ve telefonla giriş, TUS ve S3 protokolü, `import` ve `migrate`.
- PostgreSQL'e otomatik geçiş yoktur. Büyüyecek bir projeye PostgreSQL ile başlayın.

## Servisler

| Adres | Karşılığı |
|---|---|
| `/` | Studio |
| `/auth/v1` | Auth (GoTrue) |
| `/rest/v1`, `/graphql/v1` | PostgREST, `pg_graphql` |
| `/storage/v1` | Storage: S3 protokolü, TUS ve görsel dönüştürme dahil |
| `/realtime/v1` | Realtime |
| `/functions/v1` | Edge Functions (isteğe bağlı) |

## Bellek

29 Aralık 2026'da aynı bilgisayarda, iki kurulumda da Edge Functions ve bağlantı havuzu açıkken ölçüldü (`docker stats`, konteynerlerin toplamı):

| | Resmî Supabase | GoatBase |
|---|---:|---:|
| Boşta | 1.854 MiB | 301 MiB |
| 4.000 istekten hemen sonra | 2.045 MiB | 381 MiB |

GoatBase programının payı boşta 27, yükten sonra 44 MiB'dir. Tek bir ölçümdür; kullanım, veritabanına ve yüke göre değişir.

## Geliştirme

```sh
go run ./cmd/goatbase -env .env
go test ./...
go test -tags compat ./compat/...   # resmî Supabase ile karşılaştırma
```

Karşılaştırma testleri çalışan bir resmî kurulum ister; ayarları her test paketinin başında yazar. Plan ve bilinen eksikler: [PLAN.md](PLAN.md).

## Lisans

[Apache License 2.0](LICENSE). Kullanılan başka projelerin lisansları: [NOTICE](NOTICE).
