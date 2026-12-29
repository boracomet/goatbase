package storage

import "net/http"

var routes []route

func init() {
	// Static patterns come before the ones with parameters.
	routes = []route{
		{"GET", "/status", "", authNone, nil, nil, func(q *request) error { q.w.WriteHeader(200); return nil }},
		{"GET", "/health", "", authNone, nil, nil, func(q *request) error {
			return q.json(struct {
				Healthy bool `json:"healthy"`
			}{true})
		}},
		{"GET", "/version", "", authNone, nil, nil, func(q *request) error {
			q.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, err := q.w.Write([]byte(apiVersion))
			return err
		}},
		{"GET", "/.well-known/jwks.json", "", authNone, nil, nil, func(q *request) error {
			// Signed URLs use the shared secret, so there is no public key.
			q.w.Header().Set("Cache-Control", "public, max-age=600")
			q.w.Header().Set("Vary", "x-forwarded-host")
			return q.json(struct {
				Keys []any `json:"keys"`
			}{[]any{}})
		}},

		{"POST", "/bucket", "storage.bucket.create", authUser, createBucket, nil, (*request).createBucket},
		{"GET", "/bucket", "storage.bucket.list", authUser, nil, listBuckets, (*request).listBuckets},
		{"POST", "/bucket/:b/empty", "storage.bucket.empty", authService, nil, nil, (*request).emptyBucket},
		{"GET", "/bucket/:b/lifecycle", "storage.bucket.get_lifecycle", authUser, nil, nil, (*request).noLifecycle},
		{"PUT", "/bucket/:b/lifecycle", "storage.bucket.put_lifecycle", authUser, nil, nil, (*request).noLifecycle},
		{"DELETE", "/bucket/:b/lifecycle", "storage.bucket.delete_lifecycle", authUser, nil, nil, (*request).noLifecycle},
		{"GET", "/bucket/:b", "storage.bucket.get", authUser, nil, nil, (*request).getBucket},
		{"PUT", "/bucket/:b", "storage.bucket.update", authUser, updateBucket, nil, (*request).updateBucket},
		{"DELETE", "/bucket/:b", "storage.bucket.delete", authUser, nil, nil, (*request).deleteBucket},

		{"HEAD", "/object/authenticated/:b/*", "object.head_authenticated_info", authUser, nil, nil, (*request).headObject},
		{"HEAD", "/object/public/:b/*", "storage.object.info_public", authNone, nil, nil, (*request).headPublic},
		{"HEAD", "/object/info/authenticated/:b/*", "object.get_authenticated_info", authUser, nil, nil, (*request).objectInfo},
		{"HEAD", "/object/info/public/:b/*", "storage.object.info_public", authNone, nil, nil, (*request).publicInfo},
		{"HEAD", "/object/info/:b/*", "object.get_authenticated_info", authOptional, nil, nil, (*request).objectInfo},
		{"HEAD", "/object/:b/*", "object.head_authenticated_info", authOptional, nil, nil, (*request).headObject},
		{"GET", "/object/authenticated/:b/*", "storage.object.get_authenticated", authUser, nil, getQuery, (*request).getObject},
		{"GET", "/object/public/:b/*", "storage.object.get_public", authNone, nil, getQuery, (*request).getPublic},
		{"GET", "/object/sign/:b/*", "storage.object.get_signed", authNone, nil, tokenQuery, (*request).getSigned},
		{"GET", "/object/info/authenticated/:b/*", "object.get_authenticated_info", authUser, nil, nil, (*request).objectInfo},
		{"GET", "/object/info/public/:b/*", "storage.object.info_public", authNone, nil, nil, (*request).publicInfo},
		{"GET", "/object/info/:b/*", "object.get_authenticated_info", authOptional, nil, nil, (*request).objectInfo},
		{"GET", "/object/:b/*", "storage.object.get_authenticated", authOptional, nil, getQuery, (*request).getObject},

		{"POST", "/object/move", "storage.object.move", authUser, moveBody, nil, (*request).move},
		{"POST", "/object/copy", "storage.object.copy", authUser, copyBody, nil, (*request).copy},
		{"POST", "/object/list/:b", "storage.object.list", authUser, listBody, nil, (*request).listObjects},
		{"POST", "/object/list-v2/:b", "storage.object.list_v2", authUser, listV2Body, nil, (*request).listObjectsV2},
		{"POST", "/object/sign/:b", "storage.object.sign_many", authUser, signMany, nil, (*request).signObjects},
		{"POST", "/object/sign/:b/*", "storage.object.sign", authUser, signOne, nil, (*request).signObject},
		{"POST", "/object/upload/sign/:b/*", "storage.object.sign_upload_url", authUser, nil, nil, (*request).signUpload},
		{"PUT", "/object/upload/sign/:b/*", "storage.object.upload_signed", authNone, nil, tokenQuery, (*request).uploadSigned},
		{"POST", "/object/:b/*", "storage.object.upload", authUser, nil, nil, (*request).createObject},
		{"PUT", "/object/:b/*", "storage.object.upload_update", authUser, nil, nil, (*request).updateObject},
		{"DELETE", "/object/:b", "storage.object.delete_many", authUser, deleteMany, nil, (*request).deleteObjects},
		{"DELETE", "/object/:b/*", "storage.object.delete", authUser, nil, nil, (*request).deleteObject},

		{"GET", "/render/image/authenticated/:b/*", "storage.render.image_authenticated", authToken, nil, renderQuery, (*request).renderAuthenticated},
		{"GET", "/render/image/public/:b/*", "storage.render.image_public", authNone, nil, renderQuery, (*request).renderPublic},
		{"GET", "/render/image/sign/:b/*", "storage.render.image_sign", authNone, nil, tokenQuery, (*request).renderSigned},
	}
}

func (q *request) noLifecycle() error { return errFeature(q.bucket, "object lifecycles") }

var _ http.Handler = (*Server)(nil)
