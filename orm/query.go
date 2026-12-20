package orm

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	cd "github.com/muidea/magicCommon/def"
	"github.com/muidea/magicCommon/foundation/profiling"

	"github.com/muidea/magicOrm/internal/database"
	"github.com/muidea/magicOrm/internal/database/codec"
	metrics "github.com/muidea/magicOrm/internal/metrics/shared"
	"github.com/muidea/magicOrm/models"
	"github.com/muidea/magicOrm/provider"
)

type resultItems []any
type resultItemsList []resultItems

const relationMissWarnWindow = time.Minute
const relationMissWarnMaxEntries = 4096
const topLevelQueryProfileThreshold = time.Second

var relationMissWarnTracker = struct {
	sync.Mutex
	lastWarnAt map[string]time.Time
}{
	lastWarnAt: map[string]time.Time{},
}

type querySelectedColumn struct {
	fieldIndex  int
	isInlineRef bool
	fieldName   string
	fieldType   models.Type
	relationPK  models.Field
}

type queryRunner struct {
	baseRunner
	responseModel       models.Model
	responseByMask      bool
	skipProjectResponse bool
	relationCache       map[string]models.Model
	relationMisses      map[string]struct{}
	relationEdges       map[string][]any
	relationWarns       map[string]struct{}
	lastQuerySQL        string
	lastQueryArgs       int
	selectedColumns     []querySelectedColumn
}

type relationPrefetchGroup struct {
	model   models.Model
	field   models.Field
	leftIDs []any
}

type privateReadFieldSelector interface {
	AllowsPrivateReadField(name string) bool
}

func isWriteOnlyFieldSelectedForQuery(vModel models.Model, field models.Field) bool {
	constraints := field.GetSpec().GetConstraints()
	if constraints == nil || !constraints.Has(models.KeyWriteOnly) {
		return true
	}
	selector, ok := vModel.(privateReadFieldSelector)
	return ok && selector.AllowsPrivateReadField(field.GetName())
}

func durationMs(val time.Duration) float64 {
	return float64(val) / float64(time.Millisecond)
}

func selectedQueryColumns(vModel models.Model) []querySelectedColumn {
	if vModel == nil {
		return nil
	}

	fields := vModel.GetFields()
	cols := make([]querySelectedColumn, 0, len(fields))
	for idx, field := range fields {
		if !isWriteOnlyFieldSelectedForQuery(vModel, field) {
			continue
		}
		if models.IsBasicField(field) {
			if !models.IsValidField(field) && !(models.IsSliceField(field) && !models.IsPtrField(field)) {
				continue
			}
			cols = append(cols, querySelectedColumn{
				fieldIndex: idx,
				fieldName:  field.GetName(),
			})
			continue
		}
		if models.IsInlineReference(vModel, field) && (models.IsValidField(field) || models.IsAssignedField(field)) {
			cols = append(cols, querySelectedColumn{
				fieldIndex:  idx,
				isInlineRef: true,
				fieldName:   field.GetName(),
				fieldType:   field.GetType(),
			})
		}
	}

	return cols
}

func summarizeSQL(sql string) string {
	const maxSQLSummaryLen = 240

	summary := strings.Join(strings.Fields(sql), " ")
	if len(summary) <= maxSQLSummaryLen {
		return summary
	}

	return summary[:maxSQLSummaryLen] + "..."
}

func buildQueryExecutionModel(vModel models.Model, expandBasicFields bool) (ret models.Model, err *cd.Error) {
	return buildQueryExecutionModelWithOptions(vModel, expandBasicFields, true)
}

func buildFullQueryMaskModel(vModel models.Model) (ret models.Model, err *cd.Error) {
	return buildQueryExecutionModelWithOptions(vModel, true, false)
}

func buildQueryExecutionModelWithOptions(vModel models.Model, expandBasicFields, respectResponseView bool) (ret models.Model, err *cd.Error) {
	if vModel == nil {
		err = cd.NewError(cd.IllegalParam, "query model is nil")
		return
	}

	maskModel := vModel.Copy(models.OriginView)
	if !expandBasicFields {
		ret = maskModel
		return
	}

	var fieldChecker responseFieldChecker
	hasResponseChecker := false
	if respectResponseView {
		fieldChecker, hasResponseChecker = vModel.(responseFieldChecker)
	}

	for _, field := range maskModel.GetFields() {
		if !models.IsBasicField(field) || models.IsValidField(field) || models.IsPtrField(field) {
			continue
		}
		if hasResponseChecker && !models.IsPrimaryField(field) && !fieldChecker.ResponseIncludesField(field.GetName()) {
			continue
		}

		initValue, initErr := field.GetType().Interface(nil)
		if initErr != nil {
			err = initErr
			return
		}
		if initValue == nil {
			continue
		}

		setErr := field.SetValue(initValue.Get())
		if setErr != nil {
			err = setErr
			return
		}
	}

	ret = maskModel
	return
}

type queryResponseMaskProvider interface {
	HasValueMask() bool
	ResponseModel() models.Model
}

type explicitResponseModelProvider interface {
	ExplicitResponseModel() models.Model
}

type responseFieldChecker interface {
	ResponseIncludesField(name string) bool
}

func buildQueryResponseModel(vModel models.Model, filter models.Filter) (ret models.Model, responseByMask bool, err *cd.Error) {
	if filter != nil {
		if responseProvider, ok := filter.(queryResponseMaskProvider); ok {
			if responseProvider.HasValueMask() {
				responseByMask = true
				if explicitProvider, explicitOK := filter.(explicitResponseModelProvider); explicitOK {
					ret = explicitProvider.ExplicitResponseModel()
				} else {
					ret = filter.MaskModel()
				}
				return
			}

			responseModel := responseProvider.ResponseModel()
			if responseModel != nil {
				ret = responseModel
				return
			}
		}

		ret = filter.MaskModel()
		return
	}

	if vModel == nil {
		err = cd.NewError(cd.IllegalParam, "query response model is nil")
		return
	}

	ret = vModel.Copy(models.OriginView)
	return
}

func fieldIncludedInResponse(responseModel models.Model, field models.Field, responseByMask bool) bool {
	if field == nil {
		return false
	}
	if models.IsPrimaryField(field) {
		return true
	}
	if !responseByMask {
		if fieldChecker, ok := responseModel.(responseFieldChecker); ok {
			return fieldChecker.ResponseIncludesField(field.GetName())
		}
	}
	return models.IsValidField(field) || models.IsAssignedField(field)
}

func assignProjectedFieldValue(field models.Field, val any) {
	if field == nil {
		return
	}

	field.Reset()
	_ = field.GetValue().Set(val)
}

func applyQueryResponseModel(vModel, responseModel models.Model, responseByMask bool) models.Model {
	if vModel == nil || responseModel == nil {
		return vModel
	}

	projectedModel := responseModel.Copy(models.OriginView)
	primaryField := vModel.GetPrimaryField()
	if primaryField != nil && (models.IsValidField(primaryField) || models.IsAssignedField(primaryField)) {
		assignProjectedFieldValue(projectedModel.GetPrimaryField(), primaryField.GetValue().Get())
	}

	for _, field := range projectedModel.GetFields() {
		if !fieldIncludedInResponse(responseModel, field, responseByMask) {
			continue
		}

		if models.IsPrimaryField(field) {
			continue
		}

		sourceField := vModel.GetField(field.GetName())
		if sourceField == nil {
			continue
		}
		if !models.IsValidField(sourceField) && !models.IsAssignedField(sourceField) {
			assignProjectedFieldValue(field, nil)
			continue
		}

		assignProjectedFieldValue(field, sourceField.GetValue().Get())
	}

	return projectedModel
}

func canSkipProjectResponse(vModel, responseModel models.Model, responseByMask bool) bool {
	if !responseByMask || vModel == nil || responseModel == nil {
		return false
	}
	if vModel.GetName() != responseModel.GetName() || vModel.GetPkgPath() != responseModel.GetPkgPath() {
		return false
	}

	vFields := vModel.GetFields()
	rFields := responseModel.GetFields()
	if len(vFields) != len(rFields) {
		return false
	}

	for idx := range vFields {
		vField := vFields[idx]
		rField := rFields[idx]
		if vField.GetName() != rField.GetName() || !models.CompareType(vField.GetType(), rField.GetType()) || !models.CompareSpec(vField.GetSpec(), rField.GetSpec()) {
			return false
		}
		if fieldIncludedInResponse(vModel, vField, true) != fieldIncludedInResponse(responseModel, rField, true) {
			return false
		}
	}

	return true
}

func newQueryRunner(
	ctx context.Context,
	vModel models.Model,
	responseModel models.Model,
	responseByMask bool,
	executor database.Executor,
	provider provider.Provider,
	modelCodec codec.Codec,
	batchFilter bool,
	deepLevel int) *queryRunner {

	skipProjectResponse := canSkipProjectResponse(vModel, responseModel, responseByMask)

	return &queryRunner{
		baseRunner:          newBaseRunner(ctx, vModel, executor, provider, modelCodec, batchFilter, deepLevel),
		responseModel:       responseModel,
		responseByMask:      responseByMask,
		skipProjectResponse: skipProjectResponse,
		relationCache:       map[string]models.Model{},
		relationMisses:      map[string]struct{}{},
		relationEdges:       map[string][]any{},
		relationWarns:       map[string]struct{}{},
		selectedColumns:     selectedQueryColumns(vModel),
	}
}

func relationCacheKey(pkgKey string, id any) string {
	return fmt.Sprintf("%s:%v", pkgKey, id)
}

func relationEdgeKey(pkgKey, fieldName string, id any) string {
	return fmt.Sprintf("%s:%s:%v", pkgKey, fieldName, id)
}

func buildTypedValueSlice(vals []any) any {
	if len(vals) == 0 {
		return vals
	}

	elemType := reflect.TypeOf(vals[0])
	if elemType == nil {
		return vals
	}

	sliceVal := reflect.MakeSlice(reflect.SliceOf(elemType), 0, len(vals))
	for _, val := range vals {
		if reflect.TypeOf(val) != elemType {
			return vals
		}
		sliceVal = reflect.Append(sliceVal, reflect.ValueOf(val))
	}

	return sliceVal.Interface()
}

func (s *queryRunner) getCachedRelationModel(pkgKey string, id any) models.Model {
	if s == nil || s.relationCache == nil {
		return nil
	}

	return s.relationCache[relationCacheKey(pkgKey, id)]
}

func (s *queryRunner) isRelationMiss(pkgKey string, id any) bool {
	if s == nil || s.relationMisses == nil {
		return false
	}

	_, ok := s.relationMisses[relationCacheKey(pkgKey, id)]
	return ok
}

func (s *queryRunner) cacheRelationMiss(pkgKey string, id any) {
	if s == nil || s.relationMisses == nil {
		return
	}

	s.relationMisses[relationCacheKey(pkgKey, id)] = struct{}{}
}

func (s *queryRunner) shouldWarnRelationMiss(pkgKey string, id any) bool {
	if s == nil {
		return shouldWarnRelationMissGlobal(pkgKey, id)
	}
	if s.relationWarns == nil {
		s.relationWarns = map[string]struct{}{}
	}

	cacheKey := relationCacheKey(pkgKey, id)
	if _, ok := s.relationWarns[cacheKey]; ok {
		return false
	}

	s.relationWarns[cacheKey] = struct{}{}
	return shouldWarnRelationMissGlobal(pkgKey, id)
}

func shouldWarnRelationMissGlobal(pkgKey string, id any) bool {
	cacheKey := relationCacheKey(pkgKey, id)
	now := time.Now()

	relationMissWarnTracker.Lock()
	defer relationMissWarnTracker.Unlock()

	lastWarnAt, ok := relationMissWarnTracker.lastWarnAt[cacheKey]
	if ok && now.Sub(lastWarnAt) < relationMissWarnWindow {
		return false
	}
	if !ok && len(relationMissWarnTracker.lastWarnAt) >= relationMissWarnMaxEntries {
		for k, ts := range relationMissWarnTracker.lastWarnAt {
			if now.Sub(ts) >= relationMissWarnWindow {
				delete(relationMissWarnTracker.lastWarnAt, k)
			}
		}
		if len(relationMissWarnTracker.lastWarnAt) >= relationMissWarnMaxEntries {
			clear(relationMissWarnTracker.lastWarnAt)
		}
	}

	relationMissWarnTracker.lastWarnAt[cacheKey] = now
	return true
}

func (s *queryRunner) clearRelationMiss(pkgKey string, id any) {
	if s == nil || s.relationMisses == nil {
		return
	}

	delete(s.relationMisses, relationCacheKey(pkgKey, id))
}

func (s *queryRunner) cacheRelationModel(model models.Model) {
	if s == nil || s.relationCache == nil || model == nil {
		return
	}

	pkField := model.GetPrimaryField()
	if pkField == nil || !models.IsAssignedField(pkField) {
		return
	}

	pkVal := pkField.GetValue().Get()
	s.relationCache[relationCacheKey(model.GetPkgKey(), pkVal)] = model
	s.clearRelationMiss(model.GetPkgKey(), pkVal)
}

func (s *queryRunner) cacheRelationEdge(pkgKey, fieldName string, leftID any, rightIDs []any) {
	if s == nil || s.relationEdges == nil {
		return
	}

	edgeIDs := make([]any, len(rightIDs))
	copy(edgeIDs, rightIDs)
	s.relationEdges[relationEdgeKey(pkgKey, fieldName, leftID)] = edgeIDs
}

func (s *queryRunner) getCachedRelationEdge(pkgKey, fieldName string, leftID any) (ret []any, ok bool) {
	if s == nil || s.relationEdges == nil {
		return
	}

	ret, ok = s.relationEdges[relationEdgeKey(pkgKey, fieldName, leftID)]
	return
}

func (s *queryRunner) shouldLoadRelationField(field models.Field) bool {
	if field == nil || s.responseModel == nil {
		return true
	}

	return fieldIncludedInResponse(s.responseModel, field, s.responseByMask)
}

func (s *queryRunner) relationResponseModel(field models.Field) (ret models.Model, responseByMask bool, err *cd.Error) {
	if s == nil || field == nil || s.responseModel == nil {
		return
	}

	responseField := s.responseModel.GetField(field.GetName())
	if responseField == nil || !fieldIncludedInResponse(s.responseModel, responseField, s.responseByMask) {
		return
	}

	// Child relations follow the ORM built-in rule instead of caller-provided nested masks:
	// once the relation field is included in the top-level response, the child itself is
	// always queried and projected by its own lite view.
	ret, err = s.relationLiteResponseModel(field)
	if err != nil {
		return
	}

	responseByMask = false
	return
}

func (s *queryRunner) relationLiteResponseModel(field models.Field) (ret models.Model, err *cd.Error) {
	relationType := field.GetType()
	if models.IsSliceField(field) {
		relationType = relationType.Elem()
	}

	baseModel, modelErr := s.modelProvider.GetTypeModel(relationType)
	if modelErr != nil {
		err = modelErr
		return
	}

	ret = baseModel.Copy(models.LiteView)
	return
}

func (s *queryRunner) prefetchRelations(modelList []models.Model, deepLevel int) (err *cd.Error) {
	if len(modelList) == 0 || deepLevel > maxDeepLevel {
		return
	}
	if len(modelList) == 1 && deepLevel > 0 {
		return
	}

	groupMap := map[string]*relationPrefetchGroup{}
	groupIndex := []string{}
	for _, modelVal := range modelList {
		if modelVal == nil {
			continue
		}

		pkField := modelVal.GetPrimaryField()
		if pkField == nil || !models.IsAssignedField(pkField) {
			continue
		}

		leftID, leftErr := s.modelCodec.ExtractBasicFieldValue(pkField, pkField.GetValue().Get())
		if leftErr != nil {
			err = leftErr
			return
		}

		for _, field := range modelVal.GetFields() {
			if models.IsBasicField(field) || !s.shouldLoadRelationField(field) {
				continue
			}

			groupKey := fmt.Sprintf("%s:%s", modelVal.GetPkgKey(), field.GetName())
			group := groupMap[groupKey]
			if group == nil {
				group = &relationPrefetchGroup{model: modelVal, field: field}
				groupMap[groupKey] = group
				groupIndex = append(groupIndex, groupKey)
			}

			group.leftIDs = append(group.leftIDs, leftID)
		}
	}

	for _, groupKey := range groupIndex {
		group := groupMap[groupKey]
		if group == nil || len(group.leftIDs) == 0 {
			continue
		}
		if err = s.batchQueryRelationKeys(group.model, group.field, group.leftIDs); err != nil {
			return
		}
	}

	for _, groupKey := range groupIndex {
		group := groupMap[groupKey]
		if group == nil || len(group.leftIDs) == 0 {
			continue
		}

		uniqueIDs := []any{}
		seenIDs := map[string]struct{}{}
		for _, leftID := range group.leftIDs {
			rightIDs, ok := s.getCachedRelationEdge(group.model.GetPkgKey(), group.field.GetName(), leftID)
			if !ok {
				continue
			}

			for _, rightID := range rightIDs {
				rightKey := fmt.Sprintf("%v", rightID)
				if _, exists := seenIDs[rightKey]; exists {
					continue
				}
				seenIDs[rightKey] = struct{}{}
				uniqueIDs = append(uniqueIDs, rightID)
			}
		}

		if len(uniqueIDs) == 0 {
			continue
		}
		if err = s.batchQueryRelationModels(group.field, uniqueIDs, deepLevel); err != nil {
			return
		}
	}

	return
}

func (s *queryRunner) batchQueryRelationKeys(vModel models.Model, vField models.Field, leftIDs []any) (err *cd.Error) {
	if len(leftIDs) == 0 {
		return
	}

	pkField := vModel.GetPrimaryField()
	if pkField == nil {
		err = cd.NewError(cd.Unexpected, "relation owner model missing primary field")
		return
	}

	orderedIDs := []any{}
	seenIDs := map[string]struct{}{}
	for _, leftID := range leftIDs {
		normalizedID, normalizedErr := s.modelCodec.ExtractBasicFieldValue(pkField, leftID)
		if normalizedErr != nil {
			err = normalizedErr
			return
		}

		edgeKey := relationEdgeKey(vModel.GetPkgKey(), vField.GetName(), normalizedID)
		if _, exists := s.relationEdges[edgeKey]; exists {
			continue
		}
		if _, exists := seenIDs[edgeKey]; exists {
			continue
		}

		seenIDs[edgeKey] = struct{}{}
		orderedIDs = append(orderedIDs, normalizedID)
		s.cacheRelationEdge(vModel.GetPkgKey(), vField.GetName(), normalizedID, nil)
	}
	if len(orderedIDs) == 0 {
		return
	}

	relationResult, relationErr := s.sqlBuilder.BuildBatchQueryRelation(vModel, vField, orderedIDs)
	if relationErr != nil {
		err = relationErr
		return
	}

	relationType := vField.GetType()
	if models.IsSliceField(vField) {
		relationType = relationType.Elem()
	}

	relationModel, modelErr := s.modelProvider.GetTypeModel(relationType)
	if modelErr != nil {
		err = modelErr
		return
	}
	relationPK := relationModel.GetPrimaryField()
	if relationPK == nil {
		err = cd.NewError(cd.Unexpected, "relation model missing primary field")
		return
	}

	_, err = s.executor.Query(relationResult.SQL(), false, relationResult.Args()...)
	if err != nil {
		return
	}
	defer s.executor.Finish()

	for s.executor.Next() {
		var leftID any
		var rightID any
		if err = s.executor.GetField(&leftID, &rightID); err != nil {
			return
		}

		normalizedLeftID, leftErr := s.modelCodec.ExtractBasicFieldValue(pkField, leftID)
		if leftErr != nil {
			err = leftErr
			return
		}
		normalizedRightID, rightErr := s.modelCodec.ExtractBasicFieldValue(relationPK, rightID)
		if rightErr != nil {
			err = rightErr
			return
		}

		cachedIDs, _ := s.getCachedRelationEdge(vModel.GetPkgKey(), vField.GetName(), normalizedLeftID)
		cachedIDs = append(cachedIDs, normalizedRightID)
		s.cacheRelationEdge(vModel.GetPkgKey(), vField.GetName(), normalizedLeftID, cachedIDs)
	}

	return
}

func (s *queryRunner) getRelationIDs(vModel models.Model, vField models.Field) (ret resultItems, cached bool, err *cd.Error) {
	pkField := vModel.GetPrimaryField()
	if pkField != nil && models.IsAssignedField(pkField) {
		leftID, leftErr := s.modelCodec.ExtractBasicFieldValue(pkField, pkField.GetValue().Get())
		if leftErr != nil {
			err = leftErr
			return
		}

		if edgeIDs, ok := s.getCachedRelationEdge(vModel.GetPkgKey(), vField.GetName(), leftID); ok {
			ret = append(resultItems{}, edgeIDs...)
			cached = true
			return
		}
	}

	ret, err = s.innerQueryRelationKeys(vModel, vField)
	return
}

func (s *queryRunner) batchQueryRelationModels(vField models.Field, ids []any, deepLevel int) (err *cd.Error) {
	if len(ids) == 0 {
		return
	}
	if vField == nil {
		err = cd.NewError(cd.IllegalParam, "relation field is nil")
		return
	}

	relationType := vField.GetType()
	if models.IsSliceField(vField) {
		relationType = relationType.Elem()
	}

	rModel, rErr := s.modelProvider.GetTypeModel(relationType)
	if rErr != nil {
		err = rErr
		return
	}

	pkField := rModel.GetPrimaryField()
	if pkField == nil {
		err = cd.NewError(cd.Unexpected, "relation model missing primary field")
		return
	}

	// Every relation group shares this query's cache. Fetch only targets not
	// already read (or confirmed missing) by another field/branch of this query.
	// Relation edges still come from storage; this never invents an ownership edge.
	missing := make([]any, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		normalized, normalizeErr := s.modelCodec.ExtractBasicFieldValue(pkField, id)
		if normalizeErr != nil {
			return normalizeErr
		}
		key := relationCacheKey(rModel.GetPkgKey(), normalized)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if s.getCachedRelationModel(rModel.GetPkgKey(), normalized) == nil && !s.isRelationMiss(rModel.GetPkgKey(), normalized) {
			missing = append(missing, normalized)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	ids = missing

	vFilter, vErr := s.modelProvider.GetModelFilter(rModel)
	if vErr != nil {
		err = vErr
		return
	}
	if err = vFilter.In(pkField.GetName(), buildTypedValueSlice(ids)); err != nil {
		return
	}

	queryMask := rModel
	responseModel := rModel
	responseByMask := true
	if relationResponseModel, relationByMask, relationErr := s.relationResponseModel(vField); relationErr != nil {
		err = relationErr
		return
	} else if relationResponseModel != nil {
		responseModel = relationResponseModel
		responseByMask = relationByMask
		queryMask, err = buildQueryExecutionModel(responseModel, !responseByMask)
		if err != nil {
			return
		}
	} else {
		queryMask, err = buildFullQueryMaskModel(rModel)
		if err != nil {
			return
		}
	}

	rQueryRunner := newQueryRunner(s.context, queryMask, responseModel, responseByMask, s.executor, s.modelProvider, s.modelCodec, true, deepLevel+1)
	rQueryRunner.relationCache = s.relationCache
	rQueryRunner.relationMisses = s.relationMisses
	rQueryRunner.relationEdges = s.relationEdges
	queryVal, queryErr := rQueryRunner.Query(vFilter)
	if queryErr != nil {
		err = queryErr
		return
	}

	foundIDs := map[string]struct{}{}
	for _, modelVal := range queryVal {
		s.cacheRelationModel(modelVal)
		pkValue := modelVal.GetPrimaryField()
		if pkValue == nil || !models.IsAssignedField(pkValue) {
			continue
		}
		normalizedID, normalizedErr := s.modelCodec.ExtractBasicFieldValue(pkField, pkValue.GetValue().Get())
		if normalizedErr != nil {
			err = normalizedErr
			return
		}
		foundIDs[fmt.Sprintf("%v", normalizedID)] = struct{}{}
	}

	for _, id := range ids {
		normalizedID, normalizedErr := s.modelCodec.ExtractBasicFieldValue(pkField, id)
		if normalizedErr != nil {
			err = normalizedErr
			return
		}
		if _, ok := foundIDs[fmt.Sprintf("%v", normalizedID)]; ok {
			continue
		}
		s.cacheRelationMiss(rModel.GetPkgKey(), normalizedID)
	}

	return
}

func (s *queryRunner) prepareRelationIDs(relationModel models.Model, ids []any) (ordered []any, pending []any, err *cd.Error) {
	pkField := relationModel.GetPrimaryField()
	if pkField == nil {
		err = cd.NewError(cd.Unexpected, "relation model missing primary field")
		return
	}

	pendingIndex := map[string]struct{}{}
	for _, id := range ids {
		rVal, rErr := s.modelCodec.ExtractBasicFieldValue(pkField, id)
		if rErr != nil {
			err = rErr
			return
		}

		ordered = append(ordered, rVal)
		cacheKey := relationCacheKey(relationModel.GetPkgKey(), rVal)
		if s.relationCache != nil && s.relationCache[cacheKey] != nil {
			continue
		}
		if s.isRelationMiss(relationModel.GetPkgKey(), rVal) {
			continue
		}
		if _, exists := pendingIndex[cacheKey]; exists {
			continue
		}

		pending = append(pending, rVal)
		pendingIndex[cacheKey] = struct{}{}
	}

	return
}

func (s *queryRunner) queryRelationModel(vField models.Field, id any, deepLevel int) (ret models.Model, err *cd.Error) {
	if vField == nil {
		err = cd.NewError(cd.IllegalParam, "relation field is nil")
		return
	}

	relationType := vField.GetType()
	if models.IsSliceField(vField) {
		relationType = relationType.Elem()
	}

	rModel, rErr := s.modelProvider.GetTypeModel(relationType)
	if rErr != nil {
		err = rErr
		return
	}

	rVal, rErr := s.modelCodec.ExtractBasicFieldValue(rModel.GetPrimaryField(), id)
	if rErr != nil {
		err = rErr
		return
	}
	if cachedModel := s.getCachedRelationModel(rModel.GetPkgKey(), rVal); cachedModel != nil {
		ret = cachedModel
		return
	}
	if s.isRelationMiss(rModel.GetPkgKey(), rVal) {
		return
	}

	rModel.SetPrimaryFieldValue(rVal)
	vFilter, vErr := getModelFilter(rModel, s.modelProvider, s.modelCodec)
	if vErr != nil {
		err = vErr
		return
	}

	queryMask := rModel
	responseModel := rModel
	responseByMask := false
	if relationResponseModel, relationByMask, relationErr := s.relationResponseModel(vField); relationErr != nil {
		err = relationErr
		return
	} else if relationResponseModel != nil {
		responseModel = relationResponseModel
		responseByMask = relationByMask
		queryMask, err = buildQueryExecutionModel(responseModel, !responseByMask)
		if err != nil {
			return
		}
	} else {
		queryMask, err = buildFullQueryMaskModel(rModel)
		if err != nil {
			return
		}
	}

	rQueryRunner := newQueryRunner(s.context, queryMask, responseModel, responseByMask, s.executor, s.modelProvider, s.modelCodec, false, deepLevel+1)
	rQueryRunner.relationCache = s.relationCache
	rQueryRunner.relationMisses = s.relationMisses
	rQueryRunner.relationEdges = s.relationEdges
	queryVal, queryErr := rQueryRunner.Query(vFilter)
	if queryErr != nil {
		err = queryErr
		return
	}
	if len(queryVal) > 1 {
		err = cd.NewError(cd.Unexpected, fmt.Sprintf("match more than one model, model:%s, id:%v", rModel.GetPkgKey(), id))
		return
	}
	if len(queryVal) == 0 {
		s.cacheRelationMiss(rModel.GetPkgKey(), rVal)
		return
	}

	s.cacheRelationModel(queryVal[0])
	ret = queryVal[0]
	return
}

func (s *queryRunner) innerQuery(vModel models.Model, filter models.Filter) (ret resultItemsList, queryExecDuration time.Duration, rowScanDuration time.Duration, err *cd.Error) {
	queryResult, queryErr := s.sqlBuilder.BuildQuery(vModel, filter)
	if queryErr != nil {
		err = queryErr
		slog.Error("queryRunner innerQuery BuildQuery failed", "error", err.Error())
		return
	}
	s.lastQuerySQL = summarizeSQL(queryResult.SQL())
	s.lastQueryArgs = len(queryResult.Args())

	stageStartTime := time.Now()
	_, err = s.executor.Query(queryResult.SQL(), false, queryResult.Args()...)
	queryExecDuration = time.Since(stageStartTime)
	if err != nil {
		logOrmError(err, "queryRunner innerQuery executor.Query failed", "error", err.Error())
		return
	}
	defer func() {
		s.executor.Finish()
		if checked, ok := s.executor.(database.CheckedRowsExecutor); ok && err == nil {
			err = checked.RowsError()
		}
		if err != nil {
			ret = nil
		}
	}()

	fieldCount := len(s.selectedColumns)
	referenceVal := make([]any, fieldCount)
	queryList := resultItemsList{}
	stageStartTime = time.Now()
	for s.executor.Next() {
		itemValues := make(resultItems, fieldCount)
		for idx := range itemValues {
			referenceVal[idx] = &itemValues[idx]
		}

		err = s.executor.GetField(referenceVal...)
		if err != nil {
			slog.Error("queryRunner failed", "error", err.Error())
			return
		}

		queryList = append(queryList, itemValues)
	}
	rowScanDuration = time.Since(stageStartTime)

	ret = queryList
	return
}

func (s *queryRunner) resolveInlineRelationPK(colIdx int) (models.Field, *cd.Error) {
	col := &s.selectedColumns[colIdx]
	if col.relationPK != nil {
		return col.relationPK, nil
	}
	if s.modelProvider == nil || col.fieldType == nil {
		return nil, cd.NewError(cd.Unexpected, "inline relation model provider is unavailable")
	}
	relationModel, modelErr := s.modelProvider.GetTypeModel(col.fieldType)
	if modelErr != nil {
		return nil, modelErr
	}
	relationPK := relationModel.GetPrimaryField()
	if relationPK == nil {
		return nil, cd.NewError(cd.Unexpected, "inline relation model missing primary field")
	}
	col.relationPK = relationPK
	return relationPK, nil
}

func (s *queryRunner) innerAssignBasic(vModel models.Model, queryVal resultItems) (ret models.Model, err *cd.Error) {
	qModel := vModel.Copy(models.OriginView)
	qFields := qModel.GetFields()
	hasInlineRef := false
	for idx, col := range s.selectedColumns {
		if col.isInlineRef {
			hasInlineRef = true
			continue
		}
		if col.fieldIndex < 0 || col.fieldIndex >= len(qFields) {
			err = cd.NewError(cd.Unexpected, "query basic field index out of range")
			return
		}

		err = s.assignBasicField(qFields[col.fieldIndex], queryVal[idx])
		if err != nil {
			slog.Error("queryRunner failed", "error", err.Error())
			return
		}
	}

	if hasInlineRef && s.deepLevel <= maxDeepLevel {
		pkField := qModel.GetPrimaryField()
		if pkField != nil && models.IsAssignedField(pkField) {
			leftID, leftErr := s.modelCodec.ExtractBasicFieldValue(pkField, pkField.GetValue().Get())
			if leftErr != nil {
				err = leftErr
				return
			}
			for idx, col := range s.selectedColumns {
				if !col.isInlineRef {
					continue
				}
				rawVal := queryVal[idx]
				if rawVal == nil {
					s.cacheRelationEdge(qModel.GetPkgKey(), col.fieldName, leftID, nil)
					continue
				}
				relationPK, pkErr := s.resolveInlineRelationPK(idx)
				if pkErr != nil {
					err = pkErr
					return
				}
				rightID, rightErr := s.modelCodec.ExtractBasicFieldValue(relationPK, rawVal)
				if rightErr != nil {
					err = rightErr
					return
				}
				s.cacheRelationEdge(qModel.GetPkgKey(), col.fieldName, leftID, []any{rightID})
			}
		}
	}

	ret = qModel
	return
}

func (s *queryRunner) innerAssignRelations(qModel models.Model, deepLevel int) (err *cd.Error) {
	for _, field := range qModel.GetFields() {
		if models.IsBasicField(field) || !s.shouldLoadRelationField(field) {
			continue
		}
		err = s.assignModelField(qModel, field, deepLevel)
		if err != nil {
			logOrmError(err, "queryRunner failed", "error", err.Error())
			return
		}
	}

	return
}

func (s *queryRunner) innerAssign(vModel models.Model, queryVal resultItems, deepLevel int) (ret models.Model, err *cd.Error) {
	qModel, assignErr := s.innerAssignBasic(vModel, queryVal)
	if assignErr != nil {
		err = assignErr
		return
	}
	if err = s.innerAssignRelations(qModel, deepLevel); err != nil {
		return
	}

	ret = qModel
	return
}

func (s *queryRunner) assignModelField(vModel models.Model, vField models.Field, deepLevel int) (err *cd.Error) {
	vErr := s.queryRelation(vModel, vField, deepLevel)
	if vErr != nil {
		err = vErr
		logOrmError(err, "queryRunner failed", "error", err.Error())
		return
	}

	return
}

func (s *queryRunner) assignBasicField(vField models.Field, val any) (err *cd.Error) {
	if val == nil {
		// Query models are copied from the response mask. A nullable field in that
		// mask can therefore carry a non-nil zero-value seed solely to select the
		// column. SQL NULL must overwrite that seed; otherwise callers observe an
		// invented value (for example *SubjectRef("")) instead of nil.
		if models.IsPtrField(vField) {
			err = vField.SetValue(nil)
		}
		return
	}

	fVal, fErr := s.modelCodec.ExtractBasicFieldValue(vField, val)
	if fErr != nil {
		err = fErr
		slog.Error("queryRunner failed", "error", err.Error())
		return
	}

	vField.SetValue(fVal)
	return
}

func (s *queryRunner) queryRelation(vModel models.Model, vField models.Field, deepLevel int) (err *cd.Error) {
	if deepLevel > maxDeepLevel {
		return
	}

	if models.IsSliceField(vField) {
		err = s.querySliceRelation(vModel, vField, deepLevel)
		if err != nil {
			logOrmError(err, "queryRunner failed", "error", err.Error())
		}
		return
	}

	err = s.querySingleRelation(vModel, vField, deepLevel)
	if err != nil {
		logOrmError(err, "queryRunner failed", "error", err.Error())
	}
	return
}

func (s *queryRunner) querySingleRelation(vModel models.Model, vField models.Field, deepLevel int) (err *cd.Error) {
	valueList, _, valueErr := s.getRelationIDs(vModel, vField)
	if valueErr != nil {
		err = valueErr
		logOrmError(err, "queryRunner failed", "error", err.Error())
		return
	}

	vType := vField.GetType()
	valueSize := len(valueList)
	if valueSize == 0 {
		if vType.IsPtrType() {
			// A query mask may carry a non-nil seed to select this relation.
			// No persisted edge means null, never that seed object.
			return vField.SetValue(nil)
		}
		slog.Warn("query relation has no association", relationDiagnosticAttrs(vModel, vField)...)
		return
	}

	rvErr := s.innerQueryRelationSingleModel(valueList[0], vField, deepLevel)
	if rvErr != nil {
		logOrmError(rvErr, "queryRunner failed", "error", rvErr.Error())
		err = rvErr
		return
	}
	return
}

// Log the relation identity, never the object or its business field values.
// String keys may themselves be credentials, so identify them by digest.
func relationDiagnosticAttrs(owner models.Model, field models.Field) []any {
	attrs := []any{"model", owner.GetPkgKey(), "field", field.GetName(),
		"relation_model", field.GetType().GetPkgKey(), "reason", "non_pointer_relation_ids_empty"}
	primary := owner.GetPrimaryField()
	if primary == nil || primary.GetValue() == nil || !primary.GetValue().IsValid() {
		return append(attrs, "owner_id_state", "unavailable")
	}
	value := reflect.ValueOf(primary.GetValue().Get())
	if !value.IsValid() {
		return append(attrs, "owner_id_state", "unavailable")
	}
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return append(attrs, "owner_id", value.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return append(attrs, "owner_id", value.Uint())
	case reflect.String:
		digest := sha256.Sum256([]byte(value.String()))
		return append(attrs, "owner_id_sha256", fmt.Sprintf("%x", digest))
	default:
		return append(attrs, "owner_id_state", "unsupported_log_type")
	}
}

func (s *queryRunner) querySliceRelation(vModel models.Model, vField models.Field, deepLevel int) (err *cd.Error) {
	valueList, _, valueErr := s.getRelationIDs(vModel, vField)
	if valueErr != nil {
		err = valueErr
		logOrmError(err, "queryRunner failed", "error", err.Error())
		return
	}
	valueSize := len(valueList)
	if valueSize == 0 {
		return
	}

	rModelErr := s.innerQueryRelationSliceModel(valueList, vField, deepLevel)
	if rModelErr != nil {
		err = rModelErr
		logOrmError(err, "queryRunner failed", "error", rModelErr.Error())
		return
	}
	return
}

func (s *queryRunner) innerQueryRelationKeys(vModel models.Model, vField models.Field) (ret resultItems, err *cd.Error) {
	relationResult, relationErr := s.sqlBuilder.BuildQueryRelation(vModel, vField)
	if relationErr != nil {
		err = relationErr
		slog.Error("queryRunner failed", "error", err.Error())
		return
	}

	values := resultItems{}
	func() {
		_, err = s.executor.Query(relationResult.SQL(), false, relationResult.Args()...)
		if err != nil {
			logOrmError(err, "queryRunner failed", "error", err.Error())
			return
		}
		defer s.executor.Finish()

		for s.executor.Next() {
			var idVal any
			err = s.executor.GetField(&idVal)
			if err != nil {
				slog.Error("queryRunner failed", "error", err.Error())
				return
			}
			values = append(values, idVal)
		}
	}()

	if err != nil {
		return
	}

	ret = values
	return
}

func (s *queryRunner) innerQueryRelationSingleModel(id any, vField models.Field, deepLevel int) (err *cd.Error) {
	vField.Reset()
	rModel, rErr := s.queryRelationModel(vField, id, deepLevel)
	if rErr != nil {
		err = rErr
		logOrmError(err, "queryRunner assignBasicField failed", "fieldId", id, "error", err.Error())
		return
	}

	if rModel != nil {
		vField.SetValue(rModel.Interface(vField.GetType().Elem().IsPtrType()))
		return
	}

	if deepLevel < maxDeepLevel && s.shouldWarnRelationMiss(vField.GetType().GetPkgKey(), id) {
		// 到这里说明未查询到关联目标，当前行为是记录告警并保留字段为空，
		// 由调用方或外部治理流程处理关系表与目标表之间的数据不一致。
		slog.Warn("query relation failed, miss relation data", "model", vField.GetType().GetPkgKey(), "id", id)
	}
	return
}

func (s *queryRunner) innerQueryRelationSliceModel(ids []any, vField models.Field, deepLevel int) (err *cd.Error) {
	// 这里主动重置，避免VFiled的旧数据干扰
	vField.Reset()
	svModel, svErr := s.modelProvider.GetTypeModel(vField.GetType().Elem())
	if svErr != nil {
		err = svErr
		slog.Error("queryRunner failed", "error", err.Error())
		return
	}

	pkField := svModel.GetPrimaryField()
	if pkField == nil {
		err = cd.NewError(cd.Unexpected, "relation model missing primary field")
		slog.Error("queryRunner failed", "error", err.Error())
		return
	}

	idOrder, missingIDs, prepareErr := s.prepareRelationIDs(svModel, ids)
	if prepareErr != nil {
		err = prepareErr
		slog.Error("queryRunner failed", "error", err.Error())
		return
	}

	if len(missingIDs) > 0 {
		if err = s.batchQueryRelationModels(vField, missingIDs, deepLevel); err != nil {
			logOrmError(err, "queryRunner failed", "error", err.Error())
			return
		}
	}

	for _, id := range idOrder {
		cachedModel := s.getCachedRelationModel(svModel.GetPkgKey(), id)
		if cachedModel == nil && !s.isRelationMiss(svModel.GetPkgKey(), id) {
			var queryErr *cd.Error
			cachedModel, queryErr = s.queryRelationModel(vField, id, deepLevel)
			if queryErr != nil {
				err = queryErr
				logOrmError(err, "queryRunner failed", "error", err.Error())
				return
			}
		}
		if cachedModel == nil {
			if deepLevel < maxDeepLevel && s.shouldWarnRelationMiss(svModel.GetPkgKey(), id) {
				slog.Warn("query relation failed, miss relation data", "model", svModel.GetPkgKey(), "id", id)
			}
			continue
		}

		vField.AppendSliceValue(cachedModel.Interface(vField.GetType().Elem().IsPtrType()))
	}

	return
}

func (s *queryRunner) Query(filter models.Filter) (ret []models.Model, err *cd.Error) {
	queryStartTime := time.Now()
	var (
		dbQueryDuration          time.Duration
		queryExecDuration        time.Duration
		rowScanDuration          time.Duration
		assignBasicDuration      time.Duration
		prefetchRelationDuration time.Duration
		assignRelationDuration   time.Duration
		projectResponseDuration  time.Duration
	)

	if s.deepLevel == 0 && profiling.Enabled() {
		// Root phases exclude nested runner totals. Relation phase durations
		// include their nested SQL; SQL windows must not be added to these totals.
		defer func() {
			profiling.Record("query-phase", "total", time.Since(queryStartTime), err != nil)
			if err != nil {
				return // Do not publish incomplete phases as successful timings.
			}
			profiling.Record("query-phase", "execute", queryExecDuration, false)
			profiling.Record("query-phase", "scan", rowScanDuration, false)
			profiling.Record("query-phase", "assign-basic", assignBasicDuration, false)
			profiling.Record("query-phase", "prefetch-relation", prefetchRelationDuration, false)
			profiling.Record("query-phase", "assign-relation", assignRelationDuration, false)
			profiling.Record("query-phase", "project-response", projectResponseDuration, false)
		}()
	}

	if err = s.checkContext(); err != nil {
		return
	}

	stageStartTime := time.Now()
	queryValueList, queryExecDuration, rowScanDuration, queryValueErr := s.innerQuery(s.vModel, filter)
	dbQueryDuration = time.Since(stageStartTime)
	if queryValueErr != nil {
		err = queryValueErr
		logOrmError(err, "queryRunner failed", "error", err.Error())
		return
	}

	queryCount := len(queryValueList)
	if queryCount == 0 {
		return
	}
	if !s.batchFilter && queryCount > 1 {
		err = cd.NewError(cd.Unexpected, fmt.Sprintf("matched model:%s %d items value", s.vModel.GetPkgKey(), queryCount))
		slog.Warn("Query failed", "error", err.Error())
		return
	}

	sliceValue := make([]models.Model, 0, queryCount)
	stageStartTime = time.Now()
	for idx := range queryValueList {
		modelVal, modelErr := s.innerAssignBasic(s.vModel, queryValueList[idx])
		if modelErr != nil {
			err = modelErr
			slog.Error("queryRunner failed", "error", err.Error())
			return
		}
		sliceValue = append(sliceValue, modelVal)
	}
	assignBasicDuration = time.Since(stageStartTime)

	stageStartTime = time.Now()
	if err = s.prefetchRelations(sliceValue, s.deepLevel); err != nil {
		logOrmError(err, "queryRunner prefetchRelations failed", "error", err.Error())
		return
	}
	prefetchRelationDuration = time.Since(stageStartTime)

	for idx := range sliceValue {
		stageStartTime = time.Now()
		if err = s.innerAssignRelations(sliceValue[idx], s.deepLevel); err != nil {
			logOrmError(err, "queryRunner failed", "error", err.Error())
			return
		}
		assignRelationDuration += time.Since(stageStartTime)

		stageStartTime = time.Now()
		if !s.skipProjectResponse {
			sliceValue[idx] = applyQueryResponseModel(sliceValue[idx], s.responseModel, s.responseByMask)
		}
		projectResponseDuration += time.Since(stageStartTime)
	}

	totalDuration := time.Since(queryStartTime)
	if s.deepLevel == 0 && totalDuration >= topLevelQueryProfileThreshold {
		slog.Info(
			"queryRunner profile",
			"pkgKey", s.vModel.GetPkgKey(),
			"batch", s.batchFilter,
			"response_by_mask", s.responseByMask,
			"row_count", len(queryValueList),
			"total_ms", durationMs(totalDuration),
			"db_query_ms", durationMs(dbQueryDuration),
			"query_exec_ms", durationMs(queryExecDuration),
			"row_scan_ms", durationMs(rowScanDuration),
			"assign_basic_ms", durationMs(assignBasicDuration),
			"prefetch_relation_ms", durationMs(prefetchRelationDuration),
			"assign_relation_ms", durationMs(assignRelationDuration),
			"project_response_ms", durationMs(projectResponseDuration),
		)
	}

	ret = sliceValue
	return
}

func (s *impl) Query(vModel models.Model) (ret models.Model, err *cd.Error) {
	startTime := time.Now()

	defer func() {
		duration := time.Since(startTime)
		if ormMetricCollector != nil {
			ormMetricCollector.RecordOperation(string(metrics.OperationQuery), vModel, duration, cd.ToStdError(err))
		}
	}()

	if err = s.checkContext(); err != nil {
		return
	}

	if vModel == nil {
		err = cd.NewError(cd.IllegalParam, "query model is nil")
		return
	}

	// 这里主动Copy一份出来，是为了避免在查询数据过程中对源数据产生了干扰
	vModel = vModel.Copy(models.OriginView)
	vFilter, vErr := getModelFilter(vModel, s.modelProvider, s.modelCodec)
	if vErr != nil {
		err = vErr
		slog.Error("Query getModelFilter failed", "pkgKey", vModel.GetPkgKey(), "error", err.Error())
		return
	}

	responseModel := vModel.Copy(models.DetailView)
	responseByMask := false

	queryMask, maskErr := buildFullQueryMaskModel(responseModel)
	if maskErr != nil {
		err = maskErr
		slog.Error("Query buildFullQueryMaskModel failed", "pkgKey", vModel.GetPkgKey(), "error", err.Error())
		return
	}

	vQueryRunner := newQueryRunner(s.context, queryMask, responseModel, responseByMask, s.executor, s.modelProvider, s.modelCodec, false, 0)
	queryVal, queryErr := vQueryRunner.Query(vFilter)
	if queryErr != nil {
		err = queryErr
		logOrmError(err, "Query queryRunner.Query failed", "pkgKey", vModel.GetPkgKey(), "error", err.Error())
		return
	}
	if len(queryVal) != 0 {
		ret = queryVal[0]
		return
	}

	err = cd.NewError(cd.NotFound, fmt.Sprintf("no records found matching the model criteria, model pkgKey: %s, filter: %v", vModel.GetPkgKey(), vFilter))
	return
}
