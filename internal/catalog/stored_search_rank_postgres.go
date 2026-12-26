package catalog

import (
	"fmt"
	"unicode"
)

func postgresStoredSearchScorer() string {
	return fmt.Sprintf(postgresStoredSearchScoreSQL,
		postgresLexemeAlphabet(unicode.Nd),
		searchCorrectionCost, searchSuffixCost, searchConfident, searchRelaxedMax, searchFranchiseScore,
		priorPopWeight, priorVoteWeight, priorVoteDecades, searchChildDiscount,
	)
}

// The database scorer takes the same folded query and name facts as the
// SQLite function. Keep the page-wide rank expression in stored_search_sql.go.
const postgresStoredSearchScoreSQL = `
CREATE OR REPLACE FUNCTION ether_rank_sequel(word text) RETURNS boolean
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT word ~ '^[%[1]s]+$' OR word ~ '^[ivx]{1,4}$'
$$;

CREATE OR REPLACE FUNCTION ether_rank_distance(a text,b text,max_dist integer) RETURNS integer
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE
 n integer := char_length(b);
 m integer := char_length(a);
 edge integer := max_dist+1;
 prev2 integer[];
 prev integer[];
 cur integer[];
 spare integer[];
 a_chars text[];
 b_chars text[];
 first_cell integer;
 last_cell integer;
 row_best integer;
 cost integer;
 v integer;
BEGIN
 IF abs(m-n)>max_dist THEN RETURN edge; END IF;
 a_chars:=string_to_array(a,NULL); b_chars:=string_to_array(b,NULL);
 prev2:=array_fill(edge,ARRAY[n+1],ARRAY[0]); prev:=prev2; cur:=prev2;
 FOR j IN 0..least(n,max_dist) LOOP prev[j]:=j; END LOOP;
 FOR i IN 1..m LOOP
  first_cell:=greatest(1,i-max_dist); last_cell:=least(n,i+max_dist);
  cur[0]:=least(i,edge);
  row_best:=cur[0];
  IF first_cell>1 THEN cur[first_cell-1]:=edge; END IF;
  IF last_cell<n THEN cur[last_cell+1]:=edge; END IF;
  FOR j IN first_cell..last_cell LOOP
   cost:=CASE WHEN a_chars[i]=b_chars[j] THEN 0 ELSE 1 END;
   v:=least(prev[j]+1,cur[j-1]+1,prev[j-1]+cost);
   IF i>1 AND j>1 AND a_chars[i]=b_chars[j-1] AND a_chars[i-1]=b_chars[j] THEN
    v:=least(v,prev2[j-2]+1);
   END IF;
   cur[j]:=v;
   row_best:=least(row_best,v);
  END LOOP;
  IF row_best>max_dist THEN RETURN max_dist+1; END IF;
  spare:=prev2; prev2:=prev; prev:=cur; cur:=spare;
 END LOOP;
 RETURN least(prev[n],max_dist+1);
END $$;

CREATE OR REPLACE FUNCTION ether_rank_prefix(words text[],before_n integer,last_word text,base double precision,query_len integer)
RETURNS double precision LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE at_n integer := 0; word text;
BEGIN
 FOREACH word IN ARRAY words LOOP
  IF at_n=before_n THEN
   IF starts_with(word,last_word) THEN RETURN base; END IF;
   EXIT;
  END IF;
  at_n:=at_n+char_length(word);
  IF at_n>before_n THEN EXIT; END IF;
 END LOOP;
 RETURN CASE WHEN query_len>=6 THEN base-0.12 ELSE 0 END;
END $$;

CREATE OR REPLACE FUNCTION ether_rank_word_score(q jsonb,words text[],is_relaxed boolean,literal_sequels boolean)
RETURNS double precision LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE
 qw text[] := ARRAY(SELECT jsonb_array_elements_text(q->'Words'));
 n integer := cardinality(qw);
 w text; x text; edits integer; e integer; last_word boolean;
 available integer[] := ARRAY[]::integer[];
 positions integer[] := ARRAY[]::integer[];
 best_pos integer; last_pos integer := 0;
 best_cost double precision; cost double precision;
 penalty double precision := 0;
 in_order boolean := true; from_start boolean := true;
 start_pos integer := 1;
 base double precision;
BEGIN
 words:=words[1:64];
 FOR i IN 1..n LOOP
  w:=qw[i]; last_word:=i=n; best_pos:=0; best_cost:='Infinity'::double precision;
  edits:=(q->'Edits'->>(i-1))::integer;
  IF is_relaxed AND edits=0 AND char_length(w)=3 AND w !~ '^[%[1]s]+$' THEN edits:=1; END IF;
  FOR j IN 1..cardinality(words) LOOP
   IF j=ANY(available) THEN CONTINUE; END IF;
   x:=words[j]; cost:='Infinity'::double precision;
   IF x=w THEN cost:=0;
   ELSIF starts_with(x,w) AND (NOT literal_sequels OR NOT ether_rank_sequel(w) OR n=1 OR
       (last_word AND (w ~ '^[%[1]s]' OR ether_rank_sequel(x)))) THEN
    cost:=CASE WHEN last_word THEN 0 ELSE 0.03 END;
   ELSIF edits>0 THEN
    e:=ether_rank_distance(w,x,edits);
    IF e>edits AND last_word AND char_length(x)>char_length(w) THEN
     e:=ether_rank_distance(w,left(x,char_length(w)),edits);
    END IF;
    IF e<=edits THEN cost:=%[2]g*e; END IF;
   END IF;
   IF cost<best_cost OR (cost=best_cost AND best_pos>0 AND best_pos<last_pos AND j>last_pos) THEN
    best_pos:=j; best_cost:=cost;
   END IF;
  END LOOP;
  IF best_pos=0 THEN
   IF n>1 AND w IN ('a','an','the','and','of','in') THEN penalty:=penalty+0.02;
   ELSIF last_word AND is_relaxed AND last_pos>0 THEN penalty:=penalty+2*%[2]g;
   ELSE RETURN 0; END IF;
  ELSE
   available:=array_append(available,best_pos); positions:=array_append(positions,best_pos);
   last_pos:=best_pos; penalty:=penalty+best_cost;
  END IF;
 END LOOP;
 IF last_pos=0 THEN RETURN 0; END IF;
 IF words[1] IN ('a','an','the') AND positions[1]=2 THEN start_pos:=2; END IF;
 FOR i IN 1..cardinality(positions) LOOP
  IF i>1 AND positions[i]<=positions[i-1] THEN in_order:=false; END IF;
  IF positions[i]<>start_pos+i-1 THEN from_start:=false; END IF;
 END LOOP;
 base:=CASE WHEN in_order AND from_start THEN 0.80 WHEN in_order THEN 0.76 ELSE 0.72 END;
 RETURN base-least(0.1,0.015*(cardinality(words)-cardinality(positions)))-penalty;
END $$;

CREATE OR REPLACE FUNCTION ether_rank_name(q jsonb,words text[],is_relaxed boolean,literal_sequels boolean)
RETURNS double precision LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE
 qw text[] := ARRAY(SELECT jsonb_array_elements_text(q->'Words'));
 n integer := cardinality(qw);
 qj text := q->>'Join';
 qa text := q->>'NoArticle';
 qn integer := char_length(qj);
 last_word text := qw[n];
 whole boolean := (q->>'Whole')::boolean;
 edits integer := (q->>'WholeEdits')::integer;
 joined text := array_to_string(words,'');
 without_article text := '';
 offset_words text[] := words[2:];
 best double precision := 0;
 candidate text; base double precision; first_len integer; e integer; cost double precision;
BEGIN
 IF cardinality(words)=0 OR n=0 THEN RETURN 0; END IF;
 IF cardinality(words)>1 AND words[1] IN ('a','an','the') THEN
  without_article:=array_to_string(offset_words,'');
 END IF;
 IF joined=qj AND (whole OR words=qw) THEN RETURN 1; END IF;
 IF whole AND ((qa<>'' AND (qa=joined OR qa=without_article)) OR without_article=qj) THEN RETURN 0.96; END IF;
 IF joined<>qj AND starts_with(joined,qj) THEN
  best:=ether_rank_prefix(words,qn-char_length(last_word),last_word,0.86,qn);
 ELSIF qa<>'' AND starts_with(joined,qa) THEN
  best:=ether_rank_prefix(words,char_length(qa)-char_length(last_word),last_word,0.78,qn);
 ELSIF without_article<>'' AND starts_with(without_article,qj) THEN
  best:=ether_rank_prefix(offset_words,qn-char_length(last_word),last_word,0.84,qn);
 END IF;
 IF literal_sequels AND EXISTS(
  SELECT 1 FROM unnest(qw) WITH ORDINALITY AS query_word(word,pos)
  WHERE ether_rank_sequel(word) AND (n<>1 OR word ~ '^[%[1]s]') AND NOT EXISTS(
   SELECT 1 FROM unnest(words) AS name_word(x)
   WHERE x=word OR (pos=n AND starts_with(x,word) AND (word ~ '^[%[1]s]' OR ether_rank_sequel(x)))
  )
 ) THEN RETURN 0; END IF;
 IF edits>0 THEN
  FOR part IN 1..2 LOOP
   IF part=1 THEN candidate:=joined; base:=1; first_len:=char_length(words[1]);
   ELSE candidate:=without_article; base:=0.96; first_len:=char_length(words[2]); END IF;
   IF candidate='' THEN CONTINUE; END IF;
   e:=ether_rank_distance(qj,candidate,edits);
   IF e>0 AND e<=edits THEN
    cost:=CASE WHEN e=1 AND qn=char_length(candidate)+1 AND starts_with(qj,candidate)
      THEN %[3]g ELSE %[2]g*e END;
    best:=greatest(best,base-cost);
   END IF;
   IF qn>=5 THEN
    FOR width IN (qn-edits)..(qn+edits) LOOP
     IF width<=0 OR width>=char_length(candidate) OR (n=1 AND width>first_len) THEN CONTINUE; END IF;
     e:=ether_rank_distance(qj,left(candidate,width),edits);
     IF e>0 AND e<=edits THEN best:=greatest(best,0.86*base-%[2]g*e); END IF;
    END LOOP;
   END IF;
  END LOOP;
 END IF;
 IF best>=0.86 THEN RETURN best; END IF;
 best:=greatest(best,ether_rank_word_score(q,words,is_relaxed,literal_sequels));
 IF best=0 AND qn>=4 AND strpos(joined,qj)>0 THEN RETURN 0.5; END IF;
 RETURN best;
END $$;

CREATE OR REPLACE FUNCTION ether_stored_title_rank(query_data text,kind text,title_year integer,pop double precision,votes integer,
 franchise text,raw_names text,scoped integer)
RETURNS text LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE
 q jsonb := query_data::jsonb;
 yearless jsonb := q->'Yearless';
 qj text := q->>'Join';
 qa text := q->>'NoArticle';
 last_word text := q->>'Last';
 whole boolean := (q->>'Whole')::boolean;
 is_child boolean := kind IN ('season','episode');
 prior double precision :=
  %[7]g*least(1,log(1+greatest(0,CASE WHEN is_child THEN pop ELSE pop::real::double precision END))/2.5)+
  %[8]g*least(1,log(1+greatest(0,votes::double precision))/%[9]g);
 best double precision := 0;
 primary_score double precision := 0;
 relaxed double precision := 0;
 subscore double precision := 0;
 name_rank integer := 0;
 child_match integer := 0;
 begins integer := 0;
 anchor_match boolean := false;
 item record;
 words text[];
 joined text; without_article text; folded_name text;
 score double precision; alt double precision; year_score double precision;
 year_delta double precision := CASE WHEN (q->>'Year')::integer=title_year THEN 0.03 ELSE -0.15 END;
 seen text[] := ARRAY[]::text[];
BEGIN
 FOR item IN SELECT value->>'Name' AS name,value->>'Words' AS folds,(value->>'Field')::integer AS field
   FROM jsonb_array_elements(raw_names::jsonb) WITH ORDINALITY AS elements(value,pos) ORDER BY pos LOOP
  IF item.name=ANY(seen) THEN CONTINUE; END IF;
  seen:=array_append(seen,item.name);
  words:=string_to_array(item.folds COLLATE "C",' ');
  IF cardinality(words)=0 THEN CONTINUE; END IF;
  joined:=array_to_string(words,'');
  without_article:='';
  IF cardinality(words)>1 AND words[1] IN ('the','a','an') THEN
   without_article:=array_to_string(words[2:],'');
  END IF;
  IF joined=qj AND (whole OR array_to_string(words,' ')=q->>'WordsText') THEN name_rank:=2;
  ELSIF name_rank=0 AND (
   (whole AND (qj=without_article OR (qa<>'' AND qa IN (joined,without_article)))) OR
   (year_delta>0 AND joined=yearless->>'Join' AND ((yearless->>'Whole')::boolean OR array_to_string(words,' ')=yearless->>'WordsText')) OR
   ((q->>'WholeEdits')::integer>0 AND ether_rank_distance(qj,joined,1)=1)
  ) THEN name_rank:=1; END IF;

  IF is_child THEN
   folded_name:=ether_search_lower(item.name);
   IF strpos(folded_name,q->>'LowerText')>0 THEN child_match:=2; END IF;
   IF EXISTS(SELECT 1 FROM jsonb_array_elements_text(q->'ChildAnchors') AS anchors(anchor)
     WHERE strpos(folded_name,anchor)>0) THEN anchor_match:=true; END IF;
   IF item.field=0 THEN
    best:=greatest(best,ether_rank_name(q,words,false,false));
    IF jsonb_typeof(yearless)='object' THEN
     year_score:=ether_rank_name(yearless,words,false,false);
     IF year_score>0 THEN best:=greatest(best,year_score+year_delta); END IF;
    END IF;
   ELSIF item.field=1 THEN
    score:=ether_rank_name(q,words,false,false);
    best:=greatest(best,score*CASE WHEN score>=0.96 THEN 0.97 ELSE 0.88 END);
   END IF;
   CONTINUE;
  END IF;

  score:=ether_rank_name(q,words,false,true);
  IF score=1 THEN name_rank:=2; END IF;
  IF item.field=0 THEN
   primary_score:=score;
   IF (q->>'Content')::integer>=2 AND joined<>qj AND (
    CASE WHEN starts_with(joined,qj) THEN ether_rank_prefix(words,char_length(qj)-char_length(last_word),last_word,1,char_length(qj))=1
     WHEN qa<>'' AND starts_with(joined,qa) AND joined<>qa THEN ether_rank_prefix(words,char_length(qa)-char_length(last_word),last_word,1,char_length(qj))=1
     WHEN without_article<>'' AND without_article<>qj AND starts_with(without_article,qj) THEN
      ether_rank_prefix(words[2:],char_length(qj)-char_length(last_word),last_word,1,char_length(qj))=1
     ELSE false END
   ) THEN begins:=1; END IF;
  ELSE
   score:=score*CASE WHEN score>=0.96 THEN 0.97 ELSE 0.88 END;
  END IF;
  IF jsonb_typeof(yearless)='object' THEN
   year_score:=ether_rank_name(yearless,words,false,true);
   IF year_score>0 THEN score:=greatest(score,year_score+year_delta); END IF;
  END IF;
  best:=greatest(best,score);
  IF scoped<>0 AND (q->>'Substring')::boolean AND EXISTS(SELECT 1 FROM unnest(words) AS w(word) WHERE strpos(word,qj)>0) THEN
   subscore:=0.5+prior;
  END IF;
 END LOOP;

 IF is_child THEN
  IF child_match=0 AND name_rank<>0 AND anchor_match THEN child_match:=1; END IF;
  IF best>0 THEN best:=best+prior; END IF;
  IF name_rank=0 THEN best:=best*%[10]g; END IF;
 ELSE
  IF franchise<>'' THEN
   words:=string_to_array(ether_lexeme_words(franchise),' ');
   IF cardinality(words)>1 AND words[cardinality(words)]='collection' THEN words:=words[1:cardinality(words)-1]; END IF;
   score:=ether_rank_name(q,words,false,true);
   IF score>=%[4]g THEN best:=greatest(best,%[6]g-(1-least(score,1))*0.1);
   ELSIF score>=0.86 THEN best:=greatest(best,score*0.97); END IF;
  END IF;
  IF best>0 THEN best:=best+prior;
  ELSIF (q->>'Relax')::boolean THEN
   seen:=ARRAY[]::text[];
   FOR item IN SELECT value->>'Name' AS name,value->>'Words' AS folds,(value->>'Field')::integer AS field
     FROM jsonb_array_elements(raw_names::jsonb) WITH ORDINALITY AS elements(value,pos) ORDER BY pos LOOP
    IF item.name=ANY(seen) THEN CONTINUE; END IF;
    seen:=array_append(seen,item.name);
    words:=string_to_array(item.folds COLLATE "C",' ');
    score:=ether_rank_name(q,words,true,true);
    IF score=1 THEN name_rank:=2; END IF;
    alt:=CASE WHEN item.field=0 THEN score ELSE score*CASE WHEN score>=0.96 THEN 0.97 ELSE 0.88 END END;
    IF jsonb_typeof(yearless)='object' THEN
     year_score:=ether_rank_name(yearless,words,true,true);
     IF year_score>0 THEN alt:=greatest(alt,year_score+year_delta); END IF;
    END IF;
    relaxed:=greatest(relaxed,alt);
   END LOOP;
   IF relaxed>0 THEN relaxed:=least(relaxed,%[5]g)+prior; END IF;
  END IF;
 END IF;
 RETURN jsonb_build_array(best,relaxed,name_rank,child_match,primary_score,begins,subscore)::text;
END $$;
`
