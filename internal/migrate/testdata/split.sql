-- c; one
create function f() returns text language sql begin atomic select case when true then 'a;' end; select 1; end; select 2;
select E'it\'s; x' 
 'more; \' y'; select 'a\'; select "a;""b"; /* x /* ; */ ; */ select $$a;b$$, $t$;$$;$t$; create rule r as on insert to t do (select 1; select 2);
select a$$b; select 1;;; ;
create function "END"() returns int begin atomic
 -- end;
 select 1 as endx; END; vacuum (full) t
