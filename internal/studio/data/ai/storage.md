# Supabase Storage Access Guide

## Buckets and RLS
Storage bucket visibility and RLS are separate controls:
- Public buckets allow anyone with an object URL to retrieve files, and public bucket reads do not need `SELECT` policies. Never add `SELECT` or `ALL` policies to public buckets just to make reads work; broad policies like `USING (bucket_id = '...')` can allow clients to list bucket contents.
- Public profile pictures and website assets should usually use a public bucket. Add Storage RLS policies only for client-side uploads, updates, deletes, moves, or copies, and scope mutations to authenticated users plus a stable owner/path convention.
- Private buckets apply RLS to every operation, including downloads. Only prefer private buckets when files should not be directly served from public URLs; clients must download through the SDK or use signed URLs.
- If a private bucket still needs public known-object fetches without list access, use operation-scoped `SELECT` policies with `storage.allow_any_operation(array['object.get_authenticated_info', 'object.get_authenticated'])`. Never use `USING (bucket_id = '<bucket>')` by itself for this pattern.

```sql
-- Public assets or avatars: public bucket, no read policy needed.
INSERT INTO storage.buckets (id, name, public)
VALUES ('avatars', 'avatars', true)
ON CONFLICT (id) DO UPDATE SET public = true, name = EXCLUDED.name;

CREATE POLICY "Users can upload their own avatar" ON storage.objects FOR INSERT TO authenticated WITH CHECK (
  bucket_id = 'avatars' AND (storage.foldername(name))[1] = (SELECT auth.uid())::text
);
CREATE POLICY "Users can update their own avatar" ON storage.objects FOR UPDATE TO authenticated USING (
  bucket_id = 'avatars' AND (storage.foldername(name))[1] = (SELECT auth.uid())::text
) WITH CHECK (
  bucket_id = 'avatars' AND (storage.foldername(name))[1] = (SELECT auth.uid())::text
);

-- Private documents fetchable by known URL without bucket listing.
INSERT INTO storage.buckets (id, name, public)
VALUES ('published-documents', 'published-documents', false)
ON CONFLICT (id) DO UPDATE SET public = false, name = EXCLUDED.name;

CREATE POLICY "Published documents can be fetched" ON storage.objects FOR SELECT TO public USING (
  bucket_id = 'published-documents'
  AND storage.allow_any_operation(array['object.get_authenticated_info', 'object.get_authenticated'])
);
```
