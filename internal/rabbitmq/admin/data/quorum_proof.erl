Process=fun(V,N,Expected,Nodes) ->
    try
    {ok,Q}=rabbit_amqqueue:lookup(rabbit_misc:r(V,queue,N)),
    {RaName,_}=amqqueue:get_pid(Q),
    Participants=[begin
        Node=binary_to_existing_atom(B,utf8),
        Id={RaName,Node},
        try
            {ok,M,{RaName,Leader}}=erpc:call(Node,ra,members,[Id,3000],3000),
            true=is_pid(erpc:call(Node,erlang,whereis,[RaName],3000)),
            Metrics=erpc:call(Node,ra,key_metrics,[Id],3000),
            #{node=>B,members=>length(M),term=>maps:get(term,Metrics),
              state=>atom_to_binary(maps:get(state,Metrics),utf8),
              membership=>atom_to_binary(maps:get(membership,Metrics),utf8),
              leader=>atom_to_binary(Leader,utf8),error=>false}
        catch _:_ ->
            #{node=>B,error=>true}
        end
    end || B<-Nodes],
    Leaders=lists:usort([binary_to_existing_atom(L,utf8) ||
        #{leader:=L,error:=false} <- Participants]),
    case Leaders of
        [Leader] ->
            Servers=[{RaName,binary_to_existing_atom(B,utf8)} || B<-Nodes],
            {ok,Before,_}=erpc:call(Leader,ra,member_overview,[{RaName,Leader},3000],4000),
            BeforeQueryIndex=maps:get(query_index,Before),
            case ra:consistent_query(Servers,fun(_)->ok end,3000) of
                {ok,ok,{RaName,Leader}} ->
                    LeaderName=atom_to_binary(Leader,utf8),
                    PeerQueryIndex=fun(Overview,Name) ->
                        OverviewQueryIndex=maps:get(query_index,Overview),
                        case Name =:= LeaderName of
                            true -> OverviewQueryIndex;
                            false ->
                                Peer={RaName,binary_to_existing_atom(Name,utf8)},
                                Cluster=maps:get(cluster,Overview),
                                case maps:get(Peer,Cluster,undefined) of
                                    #{query_index:=QI} -> QI;
                                    _ -> 0
                                end
                        end
                    end,
                    VoterNodes=[B || #{node:=B,membership:=<<"voter">>,error:=false} <- Participants],
                    Acknowledged=fun(Overview) ->
                        [B || B<-VoterNodes,
                            PeerQueryIndex(Overview,B)>BeforeQueryIndex]
                    end,
                    Required=Expected div 2 + 1,
                    Await=fun F(0) ->
                        {ok,Overview,_}=erpc:call(Leader,ra,member_overview,
                            [{RaName,Leader},3000],4000),
                        #{vhost=>V,name=>N,expected_members=>Expected,
                          acknowledged=>Acknowledged(Overview),
                          participants=>Participants};
                    F(Tries) ->
                        {ok,Overview,_}=erpc:call(Leader,ra,member_overview,
                            [{RaName,Leader},3000],4000),
                        case length(Acknowledged(Overview)) >= Required of
                            true ->
                                #{vhost=>V,name=>N,expected_members=>Expected,
                                  acknowledged=>Acknowledged(Overview),
                                  participants=>Participants};
                            false ->
                                timer:sleep(50),
                                F(Tries-1)
                        end
                    end,
                    Await(20);
                _ ->
                    #{vhost=>V,name=>N,expected_members=>Expected,acknowledged=>[],
                      participants=>[#{node=><<"heartbeat_error">>,error=>true}]}
            end;
        _ ->
            #{vhost=>V,name=>N,expected_members=>Expected,acknowledged=>[],
              participants=>[#{node=><<"leader_error">>,error=>true}]}
    end
catch C:R:S ->
    #{vhost=>V,name=>N,expected_members=>Expected,acknowledged=>[],participants=>[],
      error=>iolist_to_binary(io_lib:format("~p",[{C,R,S}]))}
    end
end,
Results=[Process(V,N,Expected,Nodes) || {V,N,Expected,Nodes}<-{{QUEUES}}],
io:format("QUEUE_CONSENSUS=~ts~n",[rabbit_json:encode(Results)]),ok.
