package provenance

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"time"
)

func urn(kind, id string) string {
	return "urn:rag:" + kind + ":" + url.PathEscape(id)
}

func provContext() map[string]any {
	return map[string]any{
		"prov":              ProvNamespace,
		"xsd":               XSDNamespace,
		"rag":               RAGNamespace,
		"id":                "@id",
		"type":              "@type",
		"wasGeneratedBy":    map[string]any{"@id": "prov:wasGeneratedBy", "@type": "@id"},
		"used":              map[string]any{"@id": "prov:used", "@type": "@id"},
		"wasDerivedFrom":    map[string]any{"@id": "prov:wasDerivedFrom", "@type": "@id"},
		"wasAttributedTo":   map[string]any{"@id": "prov:wasAttributedTo", "@type": "@id"},
		"wasAssociatedWith": map[string]any{"@id": "prov:wasAssociatedWith", "@type": "@id"},
		"hadPrimarySource":  map[string]any{"@id": "prov:hadPrimarySource", "@type": "@id"},
		"wasInformedBy":     map[string]any{"@id": "prov:wasInformedBy", "@type": "@id"},
		"hadMember":         map[string]any{"@id": "prov:hadMember", "@type": "@id"},
		"startedAtTime":     map[string]any{"@id": "prov:startedAtTime", "@type": "xsd:dateTime"},
		"endedAtTime":       map[string]any{"@id": "prov:endedAtTime", "@type": "xsd:dateTime"},
		"generatedAtTime":   map[string]any{"@id": "prov:generatedAtTime", "@type": "xsd:dateTime"},
	}
}

func formatDateTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// RenderAnswerJSONLD serializes an AnswerProvenance into deterministic W3C
// PROV-O JSON-LD in O(N) time without external RDF libraries.
func RenderAnswerJSONLD(p AnswerProvenance) ([]byte, int, error) {
	graph := buildAnswerGraphNodes(p)
	doc := map[string]any{
		"@context": provContext(),
		"@graph":   graph,
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, 0, fmt.Errorf("marshal PROV-O JSON-LD: %w", err)
	}
	body = append(body, '\n')
	return body, len(graph), nil
}

// RenderSnapshotJSONLD serializes a PointInTimeSnapshot into deterministic W3C
// PROV-O JSON-LD representing a prov:Collection at SnapshotAt.
func RenderSnapshotJSONLD(s PointInTimeSnapshot) ([]byte, int, error) {
	graph := buildSnapshotGraphNodes(s)
	doc := map[string]any{
		"@context": provContext(),
		"@graph":   graph,
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, 0, fmt.Errorf("marshal snapshot PROV-O JSON-LD: %w", err)
	}
	body = append(body, '\n')
	return body, len(graph), nil
}

func buildAnswerGraphNodes(p AnswerProvenance) []map[string]any {
	nodes := make([]map[string]any, 0, 8+len(p.Citations)+len(p.Chunks)+len(p.TableSpans)+len(p.DocumentVersions)+len(p.PipelineRuns)+len(p.EvidencePackages)+len(p.Documents)+len(p.ConnectorSources)+len(p.AuditAnchors))
	agentSet := make(map[string]map[string]any, 4)
	addAgent := func(id, agentType, label string) string {
		if _, ok := agentSet[id]; !ok {
			agentSet[id] = map[string]any{
				"id":        id,
				"type":      []string{"prov:Agent", agentType},
				"rag:label": label,
			}
		}
		return id
	}

	userAgentID := ""
	if p.Answer.UserID != "" {
		userAgentID = addAgent(urn("user", p.Answer.UserID), "prov:Person", p.Answer.UserID)
	}
	modelAgentID := ""
	if p.Generation.Model != "" {
		modelAgentID = addAgent(urn("model", p.Generation.Model), "prov:SoftwareAgent", p.Generation.Model)
	}

	// Build version -> latest pipeline run & evidence package maps for O(1) edge linking.
	runByVersion := make(map[string]string, len(p.PipelineRuns))
	for _, pr := range p.PipelineRuns {
		runByVersion[pr.DocumentVersionID] = urn("pipeline-run", pr.PipelineRunID)
	}
	connByDoc := make(map[string]string, len(p.ConnectorSources))
	for _, cs := range p.ConnectorSources {
		connByDoc[cs.DocumentID] = connectorSourceURN(cs)
	}

	// 1. Answer entity.
	answerID := urn("answer", p.Answer.MessageID)
	genActivityID := urn("activity", p.Generation.ActivityID)
	citationURIs := make([]string, 0, len(p.Citations))
	for _, c := range p.Citations {
		citationURIs = append(citationURIs, urn("citation", c.CitationID))
	}
	ansNode := map[string]any{
		"id":                       answerID,
		"type":                     []string{"prov:Entity", "rag:Answer"},
		"wasGeneratedBy":           genActivityID,
		"generatedAtTime":          formatDateTime(p.Answer.CreatedAt),
		"rag:tenantId":             p.TenantID,
		"rag:knowledgeBaseId":      p.KnowledgeBaseID,
		"rag:conversationId":       p.ConversationID,
		"rag:status":               p.Answer.Status,
		"rag:contentSha256":        p.Answer.ContentSHA256,
		"rag:contentLength":        p.Answer.ContentLength,
		"rag:textIncluded":         p.TextIncluded,
		"rag:hasDrift":             p.Drift.HasDrift,
		"rag:citationCount":        len(p.Citations),
		"rag:authorizationVersion": p.Answer.AuthorizationScopeVersion,
	}
	if p.Answer.DigestAlg != "" {
		ansNode["rag:digestAlg"] = p.Answer.DigestAlg
	}
	if len(citationURIs) > 0 {
		ansNode["wasDerivedFrom"] = citationURIs
	}
	if userAgentID != "" {
		ansNode["wasAttributedTo"] = userAgentID
	}
	if p.Answer.ErrorCode != "" {
		ansNode["rag:errorCode"] = p.Answer.ErrorCode
	}
	if p.Answer.Content != "" {
		ansNode["rag:content"] = p.Answer.Content
	}
	nodes = append(nodes, ansNode)

	// 2. Question entity (if paired).
	usedURIs := make([]string, 0, 1+len(p.Chunks)+len(p.TableSpans))
	if p.Question != nil {
		qID := urn("question", p.Question.MessageID)
		usedURIs = append(usedURIs, qID)
		qNode := map[string]any{
			"id":                qID,
			"type":              []string{"prov:Entity", "rag:Question"},
			"generatedAtTime":   formatDateTime(p.Question.CreatedAt),
			"rag:contentSha256": p.Question.ContentSHA256,
			"rag:contentLength": p.Question.ContentLength,
		}
		if p.Question.DigestAlg != "" {
			qNode["rag:digestAlg"] = p.Question.DigestAlg
		}
		if p.Question.UserID != "" {
			qNode["wasAttributedTo"] = addAgent(urn("user", p.Question.UserID), "prov:Person", p.Question.UserID)
		}
		if p.Question.Content != "" {
			qNode["rag:content"] = p.Question.Content
		}
		nodes = append(nodes, qNode)
	}

	for _, ch := range p.Chunks {
		usedURIs = append(usedURIs, urn("chunk", ch.ChunkID))
	}
	for _, ts := range p.TableSpans {
		usedURIs = append(usedURIs, urn("table-span", ts.SpanID))
	}

	// 3. AnswerGeneration activity.
	assocAgents := make([]string, 0, 2)
	if userAgentID != "" {
		assocAgents = append(assocAgents, userAgentID)
	}
	if modelAgentID != "" {
		assocAgents = append(assocAgents, modelAgentID)
	}
	genNode := map[string]any{
		"id":            genActivityID,
		"type":          []string{"prov:Activity", "rag:AnswerGeneration"},
		"startedAtTime": formatDateTime(p.Generation.StartedAt),
		"endedAtTime":   formatDateTime(p.Generation.EndedAt),
		"rag:requestId": p.Generation.RequestID,
		"rag:status":    p.Generation.Status,
		"rag:latencyMs": p.Generation.LatencyMS,
	}
	if p.Generation.Model != "" {
		genNode["rag:model"] = p.Generation.Model
	}
	if len(usedURIs) > 0 {
		genNode["used"] = usedURIs
	}
	if len(assocAgents) > 0 {
		genNode["wasAssociatedWith"] = assocAgents
	}
	nodes = append(nodes, genNode)

	// 4. Citations.
	for _, c := range p.Citations {
		citNode := map[string]any{
			"id":                  urn("citation", c.CitationID),
			"type":                []string{"prov:Entity", "rag:Citation"},
			"generatedAtTime":     formatDateTime(c.CreatedAt),
			"rag:citationIndex":   c.CitationIndex,
			"rag:rank":            c.Rank,
			"rag:score":           c.Score,
			"rag:lifecycleStatus": c.LifecycleStatus,
			"rag:driftStatus":     c.DriftStatus,
		}
		var derived []string
		if c.ChunkID != "" {
			derived = append(derived, urn("chunk", c.ChunkID))
		}
		if c.TableAssetID != "" {
			derived = append(derived, urn("table-span", fmt.Sprintf("%s:%s:%d-%d", c.TableAssetID, c.Sheet, c.RowStart, c.RowEnd)))
		}
		if len(derived) == 0 && c.DocumentVersionID != "" {
			derived = append(derived, urn("document-version", c.DocumentVersionID))
		}
		if len(derived) == 0 && c.DocumentID != "" {
			derived = append(derived, urn("document", c.DocumentID))
		}
		if len(derived) > 0 {
			citNode["wasDerivedFrom"] = derived
		}
		if c.QuoteSHA256 != "" {
			citNode["rag:quoteSha256"] = c.QuoteSHA256
			if c.DigestAlg != "" {
				citNode["rag:digestAlg"] = c.DigestAlg
			}
		}
		if c.Quote != "" {
			citNode["rag:quote"] = c.Quote
		}
		if c.ContentPurged {
			citNode["rag:contentPurged"] = true
		}
		if c.ChunkRevision > 0 {
			citNode["rag:chunkRevision"] = c.ChunkRevision
		}
		nodes = append(nodes, citNode)
	}

	// 5. Chunks.
	for _, ch := range p.Chunks {
		chNode := map[string]any{
			"id":                  urn("chunk", ch.ChunkID),
			"type":                []string{"prov:Entity", "rag:ChunkSnapshot"},
			"generatedAtTime":     formatDateTime(ch.CreatedAt),
			"rag:ordinal":         ch.Ordinal,
			"rag:citedRevision":   ch.CitedRevision,
			"rag:currentRevision": ch.CurrentRevision,
			"rag:available":       ch.Available,
			"rag:lifecycleStatus": ch.LifecycleStatus,
			"rag:driftStatus":     ch.DriftStatus,
		}
		if ch.DocumentVersionID != "" {
			chNode["wasDerivedFrom"] = urn("document-version", ch.DocumentVersionID)
		} else if ch.DocumentID != "" {
			chNode["wasDerivedFrom"] = urn("document", ch.DocumentID)
		}
		if ch.ContentHash != "" {
			chNode["rag:contentHash"] = ch.ContentHash
		}
		if ch.HeadingPath != "" {
			chNode["rag:headingPath"] = ch.HeadingPath
		}
		if ch.PageNumber > 0 {
			chNode["rag:pageNumber"] = ch.PageNumber
		}
		if ch.SourcePath != "" {
			chNode["rag:sourcePath"] = ch.SourcePath
		}
		if ch.Editor != "" {
			chNode["wasAttributedTo"] = addAgent(urn("user", ch.Editor), "prov:Person", ch.Editor)
		}
		if ch.ContentPurged {
			chNode["rag:contentPurged"] = true
		}
		if ch.Content != "" {
			chNode["rag:content"] = ch.Content
		}
		nodes = append(nodes, chNode)
	}

	// 6. Table row spans.
	for _, ts := range p.TableSpans {
		tsNode := map[string]any{
			"id":                  urn("table-span", ts.SpanID),
			"type":                []string{"prov:Entity", "rag:TableRowSpan"},
			"generatedAtTime":     formatDateTime(ts.CreatedAt),
			"rag:tableAssetId":    ts.TableAssetID,
			"rag:rowStart":        ts.RowStart,
			"rag:rowEnd":          ts.RowEnd,
			"rag:available":       ts.Available,
			"rag:lifecycleStatus": ts.LifecycleStatus,
		}
		if ts.Sheet != "" {
			tsNode["rag:sheet"] = ts.Sheet
		}
		if ts.DocumentVersionID != "" {
			tsNode["wasDerivedFrom"] = urn("document-version", ts.DocumentVersionID)
		} else if ts.DocumentID != "" {
			tsNode["wasDerivedFrom"] = urn("document", ts.DocumentID)
		}
		nodes = append(nodes, tsNode)
	}

	// 7. Document versions.
	for _, ver := range p.DocumentVersions {
		verNode := map[string]any{
			"id":                  urn("document-version", ver.DocumentVersionID),
			"type":                []string{"prov:Entity", "rag:DocumentVersion"},
			"generatedAtTime":     formatDateTime(ver.CreatedAt),
			"rag:status":          ver.Status,
			"rag:available":       ver.Available,
			"rag:lifecycleStatus": ver.LifecycleStatus,
		}
		if ver.Version > 0 {
			verNode["rag:version"] = ver.Version
		}
		if ver.SizeBytes > 0 {
			verNode["rag:sizeBytes"] = ver.SizeBytes
		}
		if ver.ACLVersion > 0 {
			verNode["rag:aclVersion"] = ver.ACLVersion
		}
		if ver.ContentHash != "" {
			verNode["rag:contentHash"] = ver.ContentHash
		}
		if ver.DocumentID != "" {
			verNode["wasDerivedFrom"] = urn("document", ver.DocumentID)
		}
		if runURI, ok := runByVersion[ver.DocumentVersionID]; ok {
			verNode["wasGeneratedBy"] = runURI
		}
		nodes = append(nodes, verNode)
	}

	// 8. Pipeline runs (Ingestion Activities).
	for _, pr := range p.PipelineRuns {
		prNode := map[string]any{
			"id":               urn("pipeline-run", pr.PipelineRunID),
			"type":             []string{"prov:Activity", "rag:IngestionRun"},
			"startedAtTime":    formatDateTime(pr.CreatedAt),
			"endedAtTime":      formatDateTime(pr.UpdatedAt),
			"rag:pipelineType": pr.PipelineType,
			"rag:status":       pr.Status,
		}
		if pr.DocumentID != "" {
			prNode["used"] = urn("document", pr.DocumentID)
		}
		if pr.RequestID != "" {
			prNode["rag:requestId"] = pr.RequestID
		}
		if pr.TraceID != "" {
			prNode["rag:traceId"] = pr.TraceID
		}
		if len(pr.Stages) > 0 {
			stageNames := make([]string, 0, len(pr.Stages))
			for _, st := range pr.Stages {
				stageNames = append(stageNames, fmt.Sprintf("%s:%s", st.Stage, st.Status))
			}
			prNode["rag:stages"] = stageNames
		}
		nodes = append(nodes, prNode)
	}

	// 9. Evidence packages.
	for _, pkg := range p.EvidencePackages {
		pkgNode := map[string]any{
			"id":              urn("evidence-package", pkg.PackageID),
			"type":            []string{"prov:Entity", "rag:EvidencePackage"},
			"generatedAtTime": formatDateTime(pkg.CreatedAt),
			"wasDerivedFrom":  urn("document-version", pkg.DocumentVersionID),
			"rag:status":      pkg.Status,
		}
		if pkg.ContentHash != "" {
			pkgNode["rag:contentHash"] = pkg.ContentHash
		}
		if pkg.ACLVersion > 0 {
			pkgNode["rag:aclVersion"] = pkg.ACLVersion
		}
		if runURI, ok := runByVersion[pkg.DocumentVersionID]; ok {
			pkgNode["wasGeneratedBy"] = runURI
		}
		nodes = append(nodes, pkgNode)
	}

	// 10. Documents.
	for _, doc := range p.Documents {
		docNode := map[string]any{
			"id":                  urn("document", doc.DocumentID),
			"type":                []string{"prov:Entity", "rag:Document"},
			"rag:knowledgeBaseId": doc.KnowledgeBaseID,
			"rag:status":          doc.Status,
			"rag:lifecycleStatus": doc.LifecycleStatus,
			"rag:available":       doc.Available,
		}
		if doc.Filename != "" {
			docNode["rag:filename"] = doc.Filename
		}
		if doc.MimeType != "" {
			docNode["rag:mimeType"] = doc.MimeType
		}
		if doc.FolderID != "" {
			docNode["rag:folderId"] = doc.FolderID
		}
		if doc.OwnerID != "" {
			docNode["wasAttributedTo"] = addAgent(urn("user", doc.OwnerID), "prov:Person", doc.OwnerID)
		}
		if doc.CreatedAt != nil {
			docNode["generatedAtTime"] = formatDateTime(*doc.CreatedAt)
		}
		if doc.MetadataOnly {
			docNode["rag:metadataOnly"] = true
		}
		if doc.DeletedAt != nil {
			docNode["rag:deletedAt"] = formatDateTime(*doc.DeletedAt)
		}
		if connURI, ok := connByDoc[doc.DocumentID]; ok {
			docNode["hadPrimarySource"] = connURI
		}
		nodes = append(nodes, docNode)
	}

	// 11. Connector primary sources.
	for _, cs := range p.ConnectorSources {
		csNode := map[string]any{
			"id":              connectorSourceURN(cs),
			"type":            []string{"prov:Entity", "rag:ConnectorSource"},
			"rag:connectorId": cs.ConnectorID,
			"rag:status":      cs.Status,
		}
		if cs.ExternalID != "" {
			csNode["rag:externalId"] = cs.ExternalID
		}
		if cs.RemotePath != "" {
			csNode["rag:remotePath"] = cs.RemotePath
		}
		if cs.RemoteVersion != "" {
			csNode["rag:remoteVersion"] = cs.RemoteVersion
		}
		if cs.ContentHash != "" {
			csNode["rag:contentHash"] = cs.ContentHash
		}
		if cs.LastSyncedAt != nil {
			csNode["generatedAtTime"] = formatDateTime(*cs.LastSyncedAt)
		}
		nodes = append(nodes, csNode)
	}

	// 12. B8 Tamper-evident Audit Anchors.
	for _, a := range p.AuditAnchors {
		aNode := map[string]any{
			"id":               urn("audit-log", fmt.Sprintf("%d", a.AuditID)),
			"type":             []string{"prov:Entity", "rag:AuditAnchor"},
			"generatedAtTime":  formatDateTime(a.CreatedAt),
			"rag:action":       a.Action,
			"rag:resourceType": a.ResourceType,
			"rag:resourceId":   a.ResourceID,
			"rag:allowed":      a.Allowed,
			"rag:chainSeq":     a.ChainSeq,
		}
		if a.EntryHash != "" {
			aNode["rag:entryHash"] = a.EntryHash
		}
		if a.HashAlg != "" {
			aNode["rag:hashAlg"] = a.HashAlg
		}
		if a.HashKID != "" {
			aNode["rag:hashKid"] = a.HashKID
		}
		if a.ActorID != "" {
			aNode["wasAttributedTo"] = addAgent(urn("user", a.ActorID), "prov:Person", a.ActorID)
		}
		nodes = append(nodes, aNode)
	}

	// 13. Deterministic sorted agents.
	agentIDs := make([]string, 0, len(agentSet))
	for id := range agentSet {
		agentIDs = append(agentIDs, id)
	}
	sort.Strings(agentIDs)
	for _, id := range agentIDs {
		nodes = append(nodes, agentSet[id])
	}
	return nodes
}

func buildSnapshotGraphNodes(s PointInTimeSnapshot) []map[string]any {
	nodes := make([]map[string]any, 0, 1+len(s.Documents)*2+len(s.Chunks))
	snapID := urn("snapshot", fmt.Sprintf("%s@%s", s.KnowledgeBaseID, s.SnapshotAt.UTC().Format(time.RFC3339)))
	members := make([]string, 0, len(s.Documents))
	for _, doc := range s.Documents {
		if doc.ActiveVersionID != "" {
			members = append(members, urn("document-version", doc.ActiveVersionID))
		} else {
			members = append(members, urn("document", doc.DocumentID))
		}
	}
	root := map[string]any{
		"id":                    snapID,
		"type":                  []string{"prov:Collection", "prov:Entity", "rag:EvidenceSnapshot"},
		"generatedAtTime":       formatDateTime(s.SnapshotAt),
		"rag:tenantId":          s.TenantID,
		"rag:knowledgeBaseId":   s.KnowledgeBaseID,
		"rag:knowledgeBaseName": s.KnowledgeBaseName,
		"rag:totalDocuments":    s.TotalDocuments,
		"rag:textIncluded":      s.TextIncluded,
	}
	if len(members) > 0 {
		root["hadMember"] = members
	}
	nodes = append(nodes, root)

	for _, doc := range s.Documents {
		dNode := map[string]any{
			"id":                  urn("document", doc.DocumentID),
			"type":                []string{"prov:Entity", "rag:Document"},
			"generatedAtTime":     formatDateTime(doc.CreatedAt),
			"rag:filename":        doc.Filename,
			"rag:mimeType":        doc.MimeType,
			"rag:lifecycleStatus": doc.CurrentLifecycleStatus,
			"rag:driftStatus":     doc.DriftStatus,
		}
		if doc.FolderID != "" {
			dNode["rag:folderId"] = doc.FolderID
		}
		nodes = append(nodes, dNode)

		if doc.ActiveVersionID != "" {
			vNode := map[string]any{
				"id":             urn("document-version", doc.ActiveVersionID),
				"type":           []string{"prov:Entity", "rag:DocumentVersion"},
				"wasDerivedFrom": urn("document", doc.DocumentID),
				"rag:version":    doc.ActiveVersionNumber,
			}
			if doc.ActiveContentHash != "" {
				vNode["rag:contentHash"] = doc.ActiveContentHash
			}
			if doc.ActiveSizeBytes > 0 {
				vNode["rag:sizeBytes"] = doc.ActiveSizeBytes
			}
			if doc.ActiveACLVersion > 0 {
				vNode["rag:aclVersion"] = doc.ActiveACLVersion
			}
			if doc.ActiveVersionCreatedAt != nil {
				vNode["generatedAtTime"] = formatDateTime(*doc.ActiveVersionCreatedAt)
			}
			if doc.PipelineRunID != "" {
				vNode["wasGeneratedBy"] = urn("pipeline-run", doc.PipelineRunID)
				nodes = append(nodes, map[string]any{
					"id":         urn("pipeline-run", doc.PipelineRunID),
					"type":       []string{"prov:Activity", "rag:IngestionRun"},
					"used":       urn("document", doc.DocumentID),
					"rag:status": doc.PipelineStatus,
				})
			}
			nodes = append(nodes, vNode)
		}
	}

	for _, ch := range s.Chunks {
		cNode := map[string]any{
			"id":                  urn("chunk", ch.ChunkID),
			"type":                []string{"prov:Entity", "rag:ChunkSnapshot"},
			"generatedAtTime":     formatDateTime(ch.RevisionCreatedAt),
			"wasDerivedFrom":      urn("document-version", ch.DocumentVersionID),
			"rag:ordinal":         ch.Ordinal,
			"rag:activeRevision":  ch.ActiveRevision,
			"rag:currentRevision": ch.CurrentRevision,
			"rag:driftStatus":     ch.DriftStatus,
		}
		if ch.ContentHash != "" {
			cNode["rag:contentHash"] = ch.ContentHash
		}
		if ch.ContentPurged {
			cNode["rag:contentPurged"] = true
		}
		if ch.Content != "" {
			cNode["rag:content"] = ch.Content
		}
		nodes = append(nodes, cNode)
	}
	return nodes
}

func connectorSourceURN(cs ConnectorSourceNode) string {
	if cs.ExternalID != "" {
		return urn("connector-source", cs.ConnectorID+":"+cs.ExternalID)
	}
	return urn("connector-source", cs.ConnectorID+":doc:"+cs.DocumentID)
}
