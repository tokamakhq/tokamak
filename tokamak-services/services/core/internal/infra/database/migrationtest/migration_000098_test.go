package migrationtest

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test000098WorkloadLabelCapReplayAndBatchOrder(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	h.Exec(t, `SELECT record_usage_batch(jsonb_agg(jsonb_build_object(
  'user_id','42','model','m','provider','p','organization_id',42,
  'request_id','cap-'||n,'workload_class','label-'||n,
  'prompt_tokens',1,'completion_tokens',0,'total_tokens',1,
  'created_at','2031-01-01T00:00:00Z') ORDER BY n)) FROM generate_series(1,200) n`)
	require.EqualValues(t, 200, h.QueryInt(t, `SELECT count(*) FROM usage_workload_labels`))
	h.Exec(t, `SELECT record_usage_batch('[{"user_id":"42","model":"m","provider":"p","organization_id":42,"request_id":"cap-201","workload_class":"label-201","prompt_tokens":1,"completion_tokens":0,"total_tokens":1,"created_at":"2031-01-01T00:00:00Z"}]'::jsonb)`)
	require.Equal(t, "other", h.QueryStr(t, `SELECT workload_class FROM token_usage WHERE request_id='cap-201'`))
	// Replay uses the normalized value before the identity guard compares evidence.
	h.Exec(t, `SELECT record_usage_batch('[{"user_id":"42","model":"m","provider":"p","organization_id":42,"request_id":"cap-201","workload_class":"label-201","prompt_tokens":1,"completion_tokens":0,"total_tokens":1,"created_at":"2031-01-01T00:00:00Z"}]'::jsonb)`)
	require.EqualValues(t, 201, h.QueryInt(t, `SELECT count(*) FROM token_usage`))
	h.Exec(t, `SELECT record_usage_batch('[{"user_id":"42","model":"m","provider":"p","organization_id":42,"request_id":"known","workload_class":"label-1","prompt_tokens":1,"completion_tokens":0,"total_tokens":1,"created_at":"2031-01-01T00:00:00Z"}]'::jsonb)`)
	require.Equal(t, "label-1", h.QueryStr(t, `SELECT workload_class FROM token_usage WHERE request_id='known'`))
	// Observe trigger execution order, independent of caller batch arrival order.
	h.Exec(t, `CREATE TABLE label_lock_order (seq bigserial, org bigint, day date);
 CREATE FUNCTION observe_label_order() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
 BEGIN INSERT INTO label_lock_order(org,day) VALUES(NEW.organization_id,(NEW.created_at AT TIME ZONE 'UTC')::date); RETURN NEW; END $$;
 CREATE TRIGGER token_usage_aab_test_order BEFORE INSERT ON token_usage FOR EACH ROW EXECUTE FUNCTION observe_label_order()`)
	h.Exec(t, `SELECT record_usage_batch('[{"user_id":"42","model":"m","provider":"p","organization_id":44,"workload_class":"x","prompt_tokens":1,"completion_tokens":0,"total_tokens":1,"created_at":"2031-01-02T00:00:00Z"},{"user_id":"42","model":"m","provider":"p","organization_id":43,"workload_class":"x","prompt_tokens":1,"completion_tokens":0,"total_tokens":1,"created_at":"2031-01-02T00:00:00Z"},{"user_id":"42","model":"m","provider":"p","organization_id":43,"workload_class":"x","prompt_tokens":1,"completion_tokens":0,"total_tokens":1,"created_at":"2031-01-01T00:00:00Z"}]'::jsonb)`)
	require.Equal(t, "43:2031-01-01,43:2031-01-02,44:2031-01-02", h.QueryStr(t, `SELECT string_agg(org||':'||day,',' ORDER BY seq) FROM label_lock_order`))
}
