# Gobibase: Supabase'in Go ile yeniden yazımı

Araştırma tarihi: 29 Aralık 2026. Kaynak: Supabase depolarının o günkü ana dalları. İlk araştırma ve kararlar aşağıda; güncel durum hemen altta.

## Durum

İki mod da çalışıyor; aşama 0-7 bitti.

| Parça | Durum |
|---|---|
| Auth, REST, Storage, Realtime, `/pg` | Go'da; resmî sunucularla karşılaştırma testleri `compat/` altında |
| Studio | Go şablonlarıyla; loglar ve AI asistanı dahil |
| Kurulum, güncelleme, Supabase'den taşıma, migration | Hazır, `docker/` ve `README.md` |
| SQLite modu | Sunucu ve panel hazır; sınırları `README.md` içinde |

Bilinen farklar:

- Loglar yalnızca API isteklerini tutar, bellekte; PostgreSQL logları ve Logs Explorer yok.
- `/pg/query/format`, `parse` ve `deparse` 501 döner: Go'da SQL ayrıştırıcı yok.
- Asistan not defteri (notebook) oluşturmaz ve gerçek bir OpenAI anahtarıyla denenmedi.
- Studio'da küçük görünüm farkları var: API Keys sekmeleri, kullanıcı tablosunun başlığı, şema diyagramında küçük harita, Integrations'ta kategori süzgeci.
- Bağlantı havuzu Go'da değil, isteğe bağlı PgBouncer.
- Bulut Supabase projesinden taşıma denenmedi; test resmî self-hosted kurulumla yapıldı.
- SQLite modunda ilgili özelliği olmayan ekranlar gizlenir; Webhooks, Cron, Queues ve vektör araması henüz yok.

## Sonuç

**Mümkün, iki istisnayla:**

1. **1:1 uyum için PostgreSQL gerekir ve C olarak kalır.** SQLite modu daha dar kapsamlıdır. Supabase'in kendisi Postgres'in üstünde bir katmandır. RLS, `pg_graphql`, `pgvector`, `vault` ve `pg_cron` Postgres'in içinde çalışır. `supabase/postgres` imajı aynen kullanılır.
2. **Edge Functions saf Go ile birebir olmaz.** Fonksiyonlar Deno ve V8 (Rust/C++) üzerinde çalışıyor. Saf Go JavaScript motorları var, ancak tam Deno uyumluluğu sunduğunu söyleyen bir tane bulamadım. Resmi `edge-runtime` isteğe bağlı bir yan süreç olarak kalır.

Geri kalan her servis Go'ya taşınabilir. En büyük iş sunucu değil, **arayüzdür**.

## Neyin 1:1 olacağı

| Alan | Ölçüt |
|---|---|
| API | `supabase-js` ve diğer resmi istemciler, yalnızca adres değiştirilerek çalışır |
| Veritabanı | Aynı şemalar, roller ve migration'lar; mevcut bir self-hosted Supabase veritabanı açılır |
| Kurulum | Aynı `.env` anahtarları, aynı 8000 portu, aynı `setup.sh` / `run.sh` akışı |
| Arayüz | Aynı adresler, yerleşim, renkler ve davranış; ekran görüntüsü karşılaştırmasıyla ölçülür |

Hedef **self-hosted** sürümdür. Fatura, organizasyon üyeliği, branching ve compute gibi yalnızca supabase.com'da çalışan ekranlar kapsam dışıdır.

**Logo ve ad 1:1 olamaz.** Kod açık kaynaktır (Apache 2.0, MIT, PostgreSQL lisansı), ama "Supabase" adı ve logosu tescilli markadır; marka kuralları logonun yalnızca Supabase'i anlatmak için kullanılmasına izin veriyor. Gobibase kendi adını ve logosunu taşır, lisans metinleri `NOTICE` dosyasında durur. Studio'daki `CustomFont-Book.woff2` dosyasının lisansı belirsiz, o yüzden alınmaz.

## Bileşenler

Satır sayıları testler hariç, yaklaşıktır.

| Supabase | Dil | Satır | Gobibase'de | Zorluk |
|---|---|---:|---|---|
| Auth (GoTrue) | **zaten Go** | 52 bin | Fork edilip Gin'e bağlanır (MIT) | Düşük |
| postgres-meta | TypeScript | 9 bin | Go ile yeniden; SQL sorguları taşınır | Düşük |
| Envoy ağ geçidi | yapılandırma | – | Gin ara katmanı: anahtar kontrolü, CORS, yönlendirme | Düşük |
| Studio sunucu API'si | TypeScript | 83 rota dosyası | Gin rotaları | Orta |
| Storage | TypeScript | 80 bin | Go; S3 protokolü, TUS, imzalı adresler | Orta-yüksek |
| imgproxy | Go | – | Go içinde görsel dönüştürme | Orta |
| PostgREST | Haskell | 17 bin | Go; sorgu dili ve ilişki gömme birebir | **Yüksek** |
| Realtime | Elixir | 46 bin | Go; Phoenix protokolü, broadcast, presence, CDC | **Yüksek** |
| Supavisor | Elixir | 23 bin | Önce PgBouncer (Supabase da seçenek olarak sunuyor), sonra Go | Yüksek |
| Logflare + Vector | Elixir, Rust | 104 bin | Yalnızca Studio'nun sorduğu log uçları | Orta |
| Edge Runtime | Rust, JS | 96 bin Rust | Resmi yan süreç | Saf Go'da birebir değil |
| Studio arayüzü | React | **512 bin** | Aşağıdaki bölüm | **En yüksek** |

`/graphql/v1` ayrı bir servis değildir; Postgres içindeki `pg_graphql`'e gider.

## Arayüz: Pursae'deki yöntem

Pursae'de yönetim ekranları Go şablonlarıyla üretiliyor (86 sayfa şablonu, 250 bin satır Go). Blok editörü gibi ağır parçalar ise WordPress'in kendi JavaScript'ini kullanıyor. Burada da aynı ayrım geçerli:

- **Go + Gin üretir:** menüler, listeler, formlar, ayarlar, Auth, Database, Storage ve Policies ekranları.
- **Tarayıcıda JavaScript kalır:** SQL editörü (Monaco), tablo ızgarası, şema diyagramı, grafikler. Bunlar tarayıcıda çalışmak zorunda; Go yalnızca dosyaları sunar.

**Karar (29 Aralık 2026): ekranlar doğrudan Go şablonlarıyla yazılır.** React Studio ürüne gömülmez; yalnızca geliştirme sırasında ekran görüntüsü karşılaştırması için referans olarak çalıştırılır.

## Veritabanı: PostgreSQL ve SQLite

**Karar (29 Aralık 2026): ikisi de desteklenir.** Kod en baştan ortak bir veritabanı arayüzü üzerine kurulur; önce PostgreSQL, sonra SQLite tamamlanır.

| | PostgreSQL | SQLite (hafif mod) |
|---|---|---|
| Hedef | Supabase ile 1:1 | `supabase-js`'in temel kullanımı |
| Auth, CRUD, filtreler, Storage | Var | Var |
| RLS | Veritabanının kendisi | SQLite'ta yok; kurallar Go'da sorguya eklenir, sınırlı bir ifade kümesiyle |
| Realtime tablo değişiklikleri | Mantıksal replikasyon | Gobibase üzerinden yapılan yazmalar |
| Roller, PL/pgSQL, eklentiler, `pg_graphql` | Var | Yok; ilgili ekranlar gizlenir |
| Kurulum | 2 konteyner | Tek program, tek dosya |

Çevrilemeyen bir RLS kuralı sessizce atlanmaz: tabloya erişim reddedilir.

### Eklentiler

PostgreSQL modunda taşınacak bir şey yok: `supabase/postgres` imajı `pgvector`, `pg_cron`, `pgmq`, `pg_net`, Vault, `pg_graphql` ve wrapper'ları içerir, ekranları da hazırdır. Eksik olanlardan sıradaki aday Stripe Sync Engine'dir.

SQLite modunda bu eklentiler çalışmaz. Go ile yazmaya değer olanlar, sırasıyla: Webhooks, Cron, Queues, vektör araması. PostGIS gibi ağır olanlar kapsam dışıdır.

## Mimari

```
tarayıcı / supabase-js ──► :8000  gobibase (tek Go programı, Gin)
                                   ├─ /              Studio (HTTP basic auth)
                                   ├─ /auth/v1       Auth
                                   ├─ /rest/v1       PostgREST karşılığı
                                   ├─ /graphql/v1    pg_graphql'e aktarım
                                   ├─ /realtime/v1   WebSocket
                                   ├─ /storage/v1    dosyalar (disk veya S3)
                                   └─ /functions/v1  ──► edge-runtime (isteğe bağlı)
                                   │
                                   ▼
                          supabase/postgres 17  veya  SQLite dosyası
```

Varsayılan kurulumdaki 11 konteyner 2'ye iner; Edge Functions açılırsa 3 olur.

```
cmd/gobibase/        giriş noktası
internal/gateway/    anahtarlar, CORS, yönlendirme
internal/auth/       GoTrue fork'u
internal/rest/       PostgREST karşılığı
internal/realtime/   internal/storage/   internal/meta/
internal/studio/     Studio API'si ve Go şablonları
internal/db/         PostgreSQL ve SQLite sürücüleri
web/                 CSS, JS, fontlar
docker/              Supabase ile aynı .env ve betikler
compat/              gerçek Supabase ile karşılaştırma testleri
```

## Aşamalar

Her aşama kendi başına çalışır durumda biter.

| # | İş | Bitti sayılması için |
|---|---|---|
| 0 | **Temel:** Go şablonlarıyla Studio iskeleti (menü, tema, bileşenler), ortak veritabanı arayüzü, karşılaştırma testi altyapısı | İskelet referans Studio ile aynı görünüyor, tablo listesi geliyor |
| 1 | Ağ geçidi, Auth, postgres-meta; Auth, Database, tablo ve SQL editörü ekranları; kalan servisler resmi imajlardan | Bu ekranlar çalışıyor, `supabase-js` ile giriş yapılıyor |
| 2 | PostgREST karşılığı | Aynı istek iki tarafta aynı yanıtı veriyor |
| 3 | Storage ve görsel dönüştürme | Yükleme, imzalı adres, S3 istemcisi ve RLS geçiyor |
| 4 | Realtime | Broadcast, presence ve tablo değişiklikleri RLS ile geliyor |
| 5 | Loglar, bağlantı havuzu, kurulum ve güncelleme betikleri | Boş sunucuda aynı komutlarla kurulum |
| 6 | Kalan Studio ekranları | Ekran görüntüsü karşılaştırması geçiyor |
| 7 | SQLite modu | Temel `supabase-js` ve RLS testleri iki veritabanında da geçiyor |

Storage, Realtime ve log ekranları kendi servisleriyle aynı aşamada yazılır.

## 1:1 nasıl kanıtlanır

- Resmi Supabase ve Gobibase yan yana çalışır, aynı istek ikisine gider, durum kodu, başlıklar ve gövde karşılaştırılır.
- PostgREST'in test paketi (53 dosya, yaklaşık 1.280 senaryo) hazır bir şartnamedir. Haskell içinde çalıştığı için senaryoların HTTP testine çevrilmesi gerekir.
- Supabase'in kendi kurulum testleri (`docker/tests`) ve `supabase-js` testleri kullanılır.

## Riskler

| Risk | Önlem |
|---|---|
| Supabase hızla değişiyor; 11 deponun 7'sinde araştırma günü commit vardı | `self-hosted/v…` etiketlerinden birine sabitlen, sürüm sürüm ilerle |
| RLS veya JWT hatası veri sızdırır | Yetki testleri her aşamada zorunlu; aşama bitmeden gerçek veri yok |
| PostgREST'in ince davranışları | Karşılaştırma testi, elle yazılan testten önce gelir |
| Arayüzün büyüklüğü | Önce ortak bileşenler, sonra en çok kullanılan ekranlar |
| SQLite'ta RLS'i Go'nun uygulaması | Desteklenmeyen kural erişimi kapatır; aynı yetki testleri iki veritabanında çalışır |

## Benzer proje

[Fluxbase](https://github.com/nimbleflux/fluxbase): Go ile yazılmış tek programlık bir Supabase alternatifi. README'si PostgREST uyumlu REST sunduğunu söylüyor, ama `supabase-js` uyumu ya da Studio ile aynı arayüz iddiası yok. Lisansı AGPL-3.0 olduğu için kodundan alıntı yapılmamalı.

## Kaynaklar

[supabase/supabase](https://github.com/supabase/supabase) · [auth](https://github.com/supabase/auth) · [realtime](https://github.com/supabase/realtime) · [storage](https://github.com/supabase/storage) · [postgres-meta](https://github.com/supabase/postgres-meta) · [edge-runtime](https://github.com/supabase/edge-runtime) · [supavisor](https://github.com/supabase/supavisor) · [PostgREST](https://github.com/PostgREST/postgrest) · [Docker ile kurulum](https://supabase.com/docs/guides/self-hosting/docker) · [marka kuralları](https://supabase.com/brand.md)
