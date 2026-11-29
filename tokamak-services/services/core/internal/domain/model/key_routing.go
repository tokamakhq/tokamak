package model

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"tokamak/contract/utils/platformerrors"
)

// KeyRouting is what legacy routing reads to select an offering for a
// request on a model key, and what admission then prices that request at:
// every row serving each key, whatever its model (Rows), whether each of
// their models is listed (Listed) and whether their providers are active
// (Active). It is the one definition of a key's inference candidate set the
// catalog admin guard, the go-live checklist and inbox sync's automatic
// pause and resume all judge routing by.
//
// Legacy sync can attach one normalized upstream key to several models when
// providers report different canonical slugs, and inference resolves a
// request on the key across all of them (FindActiveByModelKey), so a check
// that reads one model's offerings alone can miss the offering inference
// actually selects.
type KeyRouting struct {
	// Rows are, per model key, every row serving it, whatever its model, in
	// id order (ReadKeyRouting sorts them): the rows FindByModelKey returns,
	// in any order, which admission takes the model-wide rate of the key from
	// (ModelKeyRate).
	Rows map[string][]*ProviderModel
	// Active is keyed by provider id; a provider missing or false makes its
	// rows ineligible.
	Active map[uint]bool
	// Listed holds the ids of the models among Rows' that are listed
	// (ModelCatalog.Listed): a draft or retired model's rows are not served.
	Listed map[uint]bool
}

// RoutingCandidates are the rows of one key inference can route a request
// to, provider state aside: the rows FindActiveByModelKey keeps through its
// catalog check, those whose model is listed or which have no model at all.
// RoutedOffering then drops the paused, inactive and inactive-provider ones.
func RoutingCandidates(rows []*ProviderModel, listed map[uint]bool) []*ProviderModel {
	out := make([]*ProviderModel, 0, len(rows))
	for _, row := range rows {
		if row.ModelCatalogID == nil || listed[*row.ModelCatalogID] {
			out = append(out, row)
		}
	}
	return out
}

// Candidates are key's routing candidates (RoutingCandidates).
func (k *KeyRouting) Candidates(key string) []*ProviderModel {
	return RoutingCandidates(k.Rows[key], k.Listed)
}

// Candidate reports whether pm is one of its key's routing candidates.
func (k *KeyRouting) Candidate(pm *ProviderModel) bool {
	return slices.ContainsFunc(k.Candidates(pm.ModelPublicID), func(row *ProviderModel) bool { return row.ID == pm.ID })
}

// Routed is the offering routing selects for key among its candidates
// (RoutedOffering), leaving out the offering except (0 for none).
func (k *KeyRouting) Routed(key string, except uint) *ProviderModel {
	return RoutedOffering(k.Candidates(key), k.Active, key, except)
}

// RateRows are the rows of key admission takes its model-wide rate from
// (ModelKeyRate, AdmissionBillable): every row serving it, the row
// deactivated (0 for none) left out, as after deactivating it.
func (k *KeyRouting) RateRows(key string, deactivated uint) []*ProviderModel {
	rows := make([]*ProviderModel, 0, len(k.Rows[key]))
	for _, row := range k.Rows[key] {
		if row.ID != deactivated {
			rows = append(rows, row)
		}
	}
	return rows
}

// Adopt makes each row of rows stand for the row with its id in Rows, so a
// change the caller then makes to one of them (a pause, a resume) is what a
// later decision on the same snapshot sees.
func (k *KeyRouting) Adopt(rows []*ProviderModel) {
	byID := make(map[uint]*ProviderModel, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	for key, keyed := range k.Rows {
		for i, row := range keyed {
			if own := byID[row.ID]; own != nil {
				k.Rows[key][i] = own
			}
		}
	}
}

// ProviderActiveReader reads whether providers are active, locking their
// rows FOR SHARE for the caller's transaction.
type ProviderActiveReader interface {
	ActiveForShare(ctx context.Context, ids []uint) (map[uint]bool, error)
}

// ReadKeyRouting reads the KeyRouting of keys. Called under the locks of
// every model serving the keys (LockKeyModels), it reads the providers of
// every row serving them FOR SHARE, in provider-id order, so a provider
// disable committed before the read is seen and one after it waits for the
// transaction; a provider update takes no model lock, so the two cannot
// deadlock. providers nil reads every provider as inactive.
func ReadKeyRouting(ctx context.Context, offerings ProviderModelRepository, catalogs ModelCatalogRepository, providers ProviderActiveReader, keys []string) (*KeyRouting, error) {
	rt := &KeyRouting{Rows: map[string][]*ProviderModel{}, Active: map[uint]bool{}, Listed: map[uint]bool{}}
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	if len(keys) == 0 {
		// An empty ModelPublicIDs filter reads every row.
		return rt, nil
	}
	rows, err := offerings.FindByFilter(ctx, ProviderModelFilter{ModelPublicIDs: &keys}, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the rows serving the routing names")
	}
	slices.SortStableFunc(rows, func(a, b *ProviderModel) int { return cmp.Compare(a.ID, b.ID) })
	providerIDs, modelIDs := []uint{}, []uint{}
	for _, row := range rows {
		rt.Rows[row.ModelPublicID] = append(rt.Rows[row.ModelPublicID], row)
		providerIDs = append(providerIDs, row.ProviderID)
		if row.ModelCatalogID != nil {
			modelIDs = append(modelIDs, *row.ModelCatalogID)
		}
	}
	slices.Sort(providerIDs)
	providerIDs = slices.Compact(providerIDs)
	if len(providerIDs) > 0 && providers != nil {
		if rt.Active, err = providers.ActiveForShare(ctx, providerIDs); err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read providers")
		}
	}
	slices.Sort(modelIDs)
	modelIDs = slices.Compact(modelIDs)
	if len(modelIDs) > 0 {
		models, err := catalogs.FindByIDs(ctx, modelIDs)
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the models serving the routing names")
		}
		for _, m := range models {
			if m.Listed() {
				rt.Listed[m.ID] = true
			}
		}
	}
	return rt, nil
}

// ErrKeyModelsChanged reports that a model started serving one of the keys
// between the read that chose which model locks to take and the reread
// under them: that model's lock was not taken, and taking it now would be
// out of order. The caller retries or refuses.
var ErrKeyModelsChanged = errors.New("another model started serving a routing name while it was being changed")

// ModelsServingKeys is the ids, ascending, of the models with a row serving
// one of keys.
func ModelsServingKeys(ctx context.Context, offerings ProviderModelRepository, keys []string) ([]uint, error) {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	if len(keys) == 0 {
		return nil, nil
	}
	rows, err := offerings.FindByFilter(ctx, ProviderModelFilter{ModelPublicIDs: &keys}, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the models serving the routing names")
	}
	ids := []uint{}
	for _, row := range rows {
		if row.ModelCatalogID != nil {
			ids = append(ids, *row.ModelCatalogID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// LockKeyModels locks (SELECT ... FOR UPDATE) the row of model self (0 for
// none) and of every model serving returns, in ascending model id order,
// until the transaction ends. It is the one lock order of every write that
// reads a key's routing: the catalog admin service's writes and inbox
// sync's model groups take all their model locks this way before any other
// lock (an offering row, a provider row), so two of them sharing a key wait
// for each other instead of deadlocking.
//
// serving is read before the locks and again under them: under READ
// COMMITTED, which this relies on (the reread is a new statement and sees
// what committed while it waited), a model that started serving one of the
// keys meanwhile is a lock this transaction did not take, and
// ErrKeyModelsChanged is returned rather than taking it out of order. A model
// deleted meanwhile has no row to lock and serves nothing, so it is skipped;
// self must exist.
func LockKeyModels(ctx context.Context, catalogs ModelCatalogRepository, self uint, serving func(context.Context) ([]uint, error)) error {
	want, err := lockSet(ctx, self, serving)
	if err != nil {
		return err
	}
	for _, id := range want {
		if err := catalogs.LockForUpdate(ctx, id); err != nil {
			if id != self && platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
				continue
			}
			return err
		}
	}
	got, err := lockSet(ctx, self, serving)
	if err != nil {
		return err
	}
	for _, id := range got {
		if !slices.Contains(want, id) {
			return ErrKeyModelsChanged
		}
	}
	return nil
}

func lockSet(ctx context.Context, self uint, serving func(context.Context) ([]uint, error)) ([]uint, error) {
	ids, err := serving(ctx)
	if err != nil {
		return nil, err
	}
	ids = slices.Clone(ids)
	if self != 0 {
		ids = append(ids, self)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}
