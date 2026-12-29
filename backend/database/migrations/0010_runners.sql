CREATE TABLE "runners" (
	"id" uuid PRIMARY KEY DEFAULT gen_random_uuid() NOT NULL,
	"name" varchar(63) NOT NULL,
	"token_hash" varchar(64) NOT NULL,
	"hint" varchar(4) NOT NULL,
	"created_at" timestamp with time zone DEFAULT now() NOT NULL,
	"last_seen_at" timestamp with time zone,
	"revoked_at" timestamp with time zone,
	CONSTRAINT "runners_token_hash_format" CHECK ("runners"."token_hash" ~ '^[0-9a-f]{64}$'),
	CONSTRAINT "runners_name_format" CHECK ("runners"."name" ~ '^[a-z0-9]+(-[a-z0-9]+)*$')
);
--> statement-breakpoint
CREATE UNIQUE INDEX "runners_token_hash_unique" ON "runners" USING btree ("token_hash");--> statement-breakpoint
CREATE UNIQUE INDEX "runners_active_name_unique" ON "runners" USING btree ("name") WHERE "runners"."revoked_at" is null;