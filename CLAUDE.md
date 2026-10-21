I want to build something name ASH described as:

#1. Feature extraction

Here, we apply our rules to identify a set of features that describes a problem. It's going to be plenty of them. The good thing is that while the list is extendable. Doing so, though, requires rescanning/reparsing all of The Selected Tickets, but the only cost here is CPU time.
The rules are Percona Support's condensed knowledge only about gathering the required data and analysing it, but NOT about solving tickets.

 The Condensed Knowledge is:
   - derivatives of series,
   - ratios,
   - correlations,
   - anomalies,
   - averages, and so on.

All of that gives us a set of features that identify the problem.
Here, there's also something I'd like to discuss at some stage (see my e-mail titled ,,Unification of tools and so on'' from 16/06/2025. I discussed it with PZ in Marbella, and we have a bit different opinions. The conversation is still ongoing, though)

#2. Classification.

Classifiers are essentially a higher-level abstraction of features.

Classification is built from the features extracted in point #1. A single problem can have multiple classifications (even hundreds). Sample of classifiers would be:
 - IO Saturation,
 - CPU Saturation,
 - Large instance,
 - Small instance,
 - SST issue, and so on.

Nothing fancy here, altough the fun fact is that we can already use an existing LLM to generate that from data from point #1, but with massive human curation.

#3. Clustering.

Clusters are a higher-level representation of groups of classifiers.

I believe that clusters should be a minimal set of Classifiers that form a logical entity. A cluster could be:
 - Cluster #01:
   - IO Saturation,
   - CPU Saturation,
   - Low Threads Running,

 - Cluster #02:
   - Low Free memory,
   - IO Saturation,
   - High Threads Running.

I think that, practically, it'd be beneficial if one problem could coexist across multiple clusters (with fuzzy logic to determine the degree of membership, see #4), altough that would require testing the accuracy of LLMs' replies. Fortunately, it's rather easy to build it in both (1-1, m-m) ways.


#4. Identifying The Selected Tickets needed to form a reply.

There's no magic here; we basically apply fuzzy logic (t-norms, t-products) to the clusters based on the classification of The New Problem. The New Problem (the one we are solving), then, can be, for example, in a set of:

 - [63% of Cluster A, 98% of Cluster B, 2% of Cluster C.]
 - [90% of Cluster D, 1% of Cluster E]
 - [1% of Cluster F, 2% of Cluster G, 3% of Cluster H.]

The cut-off values have to be empirical, but anything <40% probably would be useless. If problems often occur in high values in two or more different Clusters, then it does not necessarily mean that the clustering method is wrong.


The good thing here is that our model CAN say: ,,I'm sorry Dave, I'm afraid I can't do that'' and it will happen if it can’t find anything matching The New Problem (after cut-offs). I think it's the safe way, and it would mean that some particular problems need to be solved by the Organic Intelligence, but even then, we'd already have a lot of data analysed. I think it should also give us a decent level of confidence in the potential replies.

#5. We use an LLM to get the next steps, results, or anything else it can generate.

At this stage:
  * We have The New Problem processed and in a stage after applying classifiers, clustering and fuzzy-matching to The Selected Tickets.
  * We give LLM those common skills, agents if needed, and, in a perfect world, things from the appendix below.
 The outcome should be a decent reply or the lack of reply (Sorry Dave, can’t do, no data).



Appendix:

 #A1. How to increase the accuracy of LLM in that case?

After point #2 or point #3 (to be chosen based on the results), we could add the use of previously built small (soft) Markov Models to address problems specific to particular clusters (and maybe classifiers; I'm not sure here). That should give us better accuracy and make the process way cheaper. Think about it as a super-skill.

#A2. Knowledge Base

I really believe that the era of AI changed the way content is consumed. I also believe that our Knowledge Base should be closer to skills/solutions (solutions to tightly constrained problems), with a potential human-readable representation similar to what we have known (a human-verified, cached version of the representation only), or more flexible, where you can dynamically modify it to your needs.

If we were to use our AI as described above, KB articles would become part of The Selected Tickets with a small set of features, or be forcibly set to classifiers (with very high confidence).

#A3. Saying no by the model.

I think that from the customer's point of view, that’s a positive thing, as it’s actively fighting with the hallucinations. I know absolutely nothing about marketing, but maybe it’s a ,,selling point’’? 

